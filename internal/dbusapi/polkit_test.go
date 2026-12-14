package dbusapi

import (
	"bufio"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// polkitDecision is how the fake bus answers CheckAuthorization.
type polkitDecision atomic.Int32

const (
	polkitAllows      int32 = iota // authorized
	polkitDenies                   // answered "no"
	polkitChallenges               // authenticating would do, no agent answered
	polkitRefuses                  // org.freedesktop.PolicyKit1.Error.NotAuthorized
	polkitUnreachable              // the authority is not on the bus
	polkitGarbles                  // a reply of another shape
)

func (d *polkitDecision) set(v int32) { (*atomic.Int32)(d).Store(v) }
func (d *polkitDecision) get() int32  { return (*atomic.Int32)(d).Load() }

// busCall is one method call the fake bus received.
type busCall struct {
	destination string
	path        dbus.ObjectPath
	iface       string
	member      string
	body        []any
}

// fakeCallerPID is the pid the fake bus reports for every caller.
const fakeCallerPID = 4242

// fakeBus plays the bus on one end of a pipe for a gateway that is never
// run. It accepts the gateway's D-Bus authentication, answers
// org.freedesktop.DBus.GetConnectionUnixProcessID with a fixed pid, routes
// CheckAuthorization to the decision and fails everything else. Each call is
// published on the returned channel before it is answered; the channel
// closes when the peer hangs up.
func fakeBus(end io.ReadWriteCloser, decision *polkitDecision) <-chan busCall {
	calls := make(chan busCall, 32)
	go func() {
		defer close(calls)
		defer end.Close()
		br := bufio.NewReader(end)
		bw := bufio.NewWriter(end)
		if err := serverSASL(br, bw, fakeBusGUID); err != nil {
			return
		}
		for {
			msg, err := dbus.DecodeMessage(br)
			if err != nil {
				return
			}
			if msg.Type != dbus.TypeMethodCall {
				continue
			}
			calls <- busCall{
				destination: headerString(msg, dbus.FieldDestination),
				path:        headerObjectPath(msg),
				iface:       headerString(msg, dbus.FieldInterface),
				member:      headerString(msg, dbus.FieldMember),
				body:        msg.Body,
			}
			serial := msg.Serial()
			var reply *dbus.Message
			switch headerString(msg, dbus.FieldMember) {
			case "GetConnectionUnixProcessID":
				reply = busReply(serial, uint32(fakeCallerPID))
			case "CheckAuthorization":
				switch decision.get() {
				case polkitAllows:
					reply = busReply(serial, polkitResult{Authorized: true})
				case polkitDenies:
					reply = busReply(serial, polkitResult{})
				case polkitChallenges:
					reply = busReply(serial, polkitResult{Challenge: true})
				case polkitRefuses:
					reply = busError(serial, "org.freedesktop.PolicyKit1.Error.NotAuthorized",
						"Subject is not authorized")
				case polkitUnreachable:
					reply = busError(serial, "org.freedesktop.DBus.Error.ServiceUnknown",
						"The name is not activatable")
				default:
					reply = busReply(serial, true, map[string]string{})
				}
			default:
				reply = busError(serial, "org.freedesktop.DBus.Error.UnknownMethod", "unknown method")
			}
			if err := reply.EncodeTo(bw, binary.LittleEndian); err != nil {
				return
			}
			if err := bw.Flush(); err != nil {
				return
			}
		}
	}()
	return calls
}

// fakeBusGUID is the server GUID the fake bus announces while the gateway
// authenticates.
const fakeBusGUID = "0123456789abcdef0123456789abcdef"

func headerString(msg *dbus.Message, field dbus.HeaderField) string {
	s, _ := msg.Headers[field].Value().(string)
	return s
}

func headerObjectPath(msg *dbus.Message) dbus.ObjectPath {
	p, _ := msg.Headers[dbus.FieldPath].Value().(dbus.ObjectPath)
	return p
}

// busReply and busError build the answers a bus peer returns to a method
// call: both quote the call's serial in the reply-serial header.
func busReply(serial uint32, body ...any) *dbus.Message {
	return wireAnswer(dbus.TypeMethodReply, serial, body)
}

func busError(serial uint32, name, text string) *dbus.Message {
	msg := wireAnswer(dbus.TypeError, serial, []any{text})
	msg.Headers[dbus.FieldErrorName] = dbus.MakeVariant(name)
	return msg
}

func wireAnswer(msgType dbus.Type, serial uint32, body []any) *dbus.Message {
	return &dbus.Message{
		Type: msgType,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldReplySerial: dbus.MakeVariant(serial),
			dbus.FieldSender:      dbus.MakeVariant(":1.0"),
			dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf(body...)),
		},
		Body: body,
	}
}

// startGated builds a system-mode gateway with polkit on, never run, whose
// bus connection leads to a fake bus instead of the system bus daemon. The
// gateway's end is authenticated the way a real connection is, which is
// what starts reading its replies.
func startGated(t *testing.T, env *testEnv, decision *polkitDecision) (*Gateway, <-chan busCall) {
	t.Helper()
	g, err := New(Options{Mode: "system", Polkit: true, Store: env.st, Router: env.rt})
	if err != nil {
		t.Fatalf("New gated gateway: %v", err)
	}
	gwEnd, busEnd := net.Pipe()
	busCalls := fakeBus(busEnd, decision)
	conn, err := dbus.NewConn(gwEnd)
	if err != nil {
		t.Fatalf("bus connection: %v", err)
	}
	if err := conn.Auth(nil); err != nil {
		t.Fatalf("bus authentication: %v", err)
	}
	g.setBusConn(conn)
	t.Cleanup(func() {
		conn.Close()
		// The fake bus exits on EOF; wait for it so it never answers late.
		for range busCalls {
		}
	})
	return g, busCalls
}

func nextBusCall(t *testing.T, calls <-chan busCall) busCall {
	t.Helper()
	select {
	case c := <-calls:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway sent no bus call")
		return busCall{}
	}
}

func wantNoBusCall(t *testing.T, calls <-chan busCall) {
	t.Helper()
	select {
	case c := <-calls:
		t.Fatalf("unexpected bus call %s.%s to %s", c.iface, c.member, c.destination)
	default:
	}
}

// keysCall is a method call on io.kleinia.Keys1 from the unique name :1.0.
func keysCall(member string, body ...any) *dbus.Message {
	msg := callMessage(member, body...)
	msg.Headers[dbus.FieldInterface] = dbus.MakeVariant(ifaceKeys)
	return msg
}

// deniedByPolkit reports whether derr is the gateway's NotAuthorized error.
func deniedByPolkit(derr *dbus.Error) bool {
	return derr != nil && derr.Name == ErrorNotAuthorized
}

// nextAuthorization drains one gated call's bus traffic — pid lookup, then
// the check — and returns the CheckAuthorization request.
func nextAuthorization(t *testing.T, calls <-chan busCall) busCall {
	t.Helper()
	lookup := nextBusCall(t, calls)
	if lookup.destination != "org.freedesktop.DBus" || lookup.path != dbus.ObjectPath("/org/freedesktop/DBus") ||
		lookup.iface != "org.freedesktop.DBus" || lookup.member != "GetConnectionUnixProcessID" {
		t.Fatalf("pid lookup went to %q %q %q.%q", lookup.destination, lookup.path, lookup.iface, lookup.member)
	}
	if len(lookup.body) != 1 || lookup.body[0] != ":1.0" {
		t.Errorf("pid lookup asked for %v, want the caller's unique name :1.0", lookup.body)
	}
	check := nextBusCall(t, calls)
	if check.destination != "org.freedesktop.PolicyKit1" ||
		check.path != dbus.ObjectPath("/org/freedesktop/PolicyKit1/Authority") ||
		check.iface != "org.freedesktop.PolicyKit1.Authority" || check.member != "CheckAuthorization" {
		t.Fatalf("check went to %q %q %q.%q", check.destination, check.path, check.iface, check.member)
	}
	wantNoBusCall(t, calls)
	return check
}

// assertAuthorizationRequest pins the CheckAuthorization argument list: the
// subject is the caller's bus name and polkit may interact with the user,
// which is what makes it show its password dialog.
func assertAuthorizationRequest(t *testing.T, body []any, action string) {
	t.Helper()
	if len(body) != 5 {
		t.Fatalf("CheckAuthorization carries %d argument(s), want 5: %v", len(body), body)
	}
	kind, _ := body[0].([]any)[0].(string)
	details, _ := body[0].([]any)[1].(map[string]dbus.Variant)
	name, _ := details["name"].Value().(string)
	if kind != "system-bus-name" || name != ":1.0" {
		t.Errorf("subject is %q for %q, want system-bus-name for the caller :1.0", kind, name)
	}
	if body[1] != action {
		t.Errorf("checked action %v, want %s", body[1], action)
	}
	if flags, _ := body[3].(uint32); flags != 1 {
		t.Errorf("CheckAuthorization flags = %d, want 1 (allow user interaction)", flags)
	}
}

// TestAuthorizeAsksThePolkitAuthority drives the gate the way the daemon
// meets it on the system bus: the caller's pid is looked up on
// org.freedesktop.DBus, the action is checked on polkitd's Authority object,
// and only its explicit "yes" lets a mutating method run.
func TestAuthorizeAsksThePolkitAuthority(t *testing.T) {
	env := startEnv(t)
	var probes atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		fmt.Fprint(w, `{"data":[{"id":"model-a"}]}`)
	}))
	defer ts.Close()

	payload := validSourcePayload()
	payload["base_url"] = ts.URL
	var id uint32
	call(t, env, "io.kleinia.Sources1.AddSource", marshalPayload(t, payload)).Store(&id)

	var decision polkitDecision
	gated, calls := startGated(t, env, &decision)

	// Allowed: TestSource runs under the manage action.
	decision.set(polkitAllows)
	if _, derr := gated.invoke(callMessage("TestSource", id)); derr != nil {
		t.Fatalf("TestSource with polkit allowing: %v", derr)
	}
	if n := probes.Load(); n != 1 {
		t.Fatalf("TestSource reached the upstream %d time(s), want 1", n)
	}
	assertAuthorizationRequest(t, nextAuthorization(t, calls).body, ActionManage)

	// Issuing a key is the one method asked about under the grant action.
	var issued string
	if ret, derr := gated.invoke(keysCall("IssueKey", "someone", "{}")); derr != nil {
		t.Fatalf("IssueKey with polkit allowing: %v", derr)
	} else if issued, _ = ret[0].(string); issued == "" {
		t.Fatal("IssueKey with polkit allowing returned no key")
	}
	assertAuthorizationRequest(t, nextAuthorization(t, calls).body, ActionGrant)

	// Denied: the method is not reached, the upstream is left alone and the
	// denial names the action and the caller's pid.
	decision.set(polkitDenies)
	_, derr := gated.invoke(callMessage("TestSource", id))
	if !deniedByPolkit(derr) {
		t.Fatalf("TestSource with polkit denying: error = %v, want %s", derr, ErrorNotAuthorized)
	}
	if text := fmt.Sprint(derr.Body); !strings.Contains(text, ActionManage) ||
		!strings.Contains(text, fmt.Sprintf("pid %d", fakeCallerPID)) {
		t.Errorf("denial %s does not name the action and the resolved pid %d", text, fakeCallerPID)
	}
	nextAuthorization(t, calls)

	// Refused with an error, as when the user dismisses the password dialog:
	// a denial carrying polkit's own words.
	decision.set(polkitRefuses)
	_, derr = gated.invoke(callMessage("TestSource", id))
	if text := fmt.Sprint(derr.Body); !deniedByPolkit(derr) || !strings.Contains(text, "Subject is not authorized") {
		t.Fatalf("TestSource with polkit refusing: error = %v, want %s carrying polkit's reason", derr, ErrorNotAuthorized)
	}
	nextAuthorization(t, calls)

	// A challenge: the caller could authenticate, but no agent answered.
	decision.set(polkitChallenges)
	_, derr = gated.invoke(callMessage("TestSource", id))
	if text := fmt.Sprint(derr.Body); !deniedByPolkit(derr) || !strings.Contains(text, "administrator's password") {
		t.Fatalf("TestSource with polkit challenging: error = %v, want %s saying the password is needed", derr, ErrorNotAuthorized)
	}
	nextAuthorization(t, calls)

	// Unreachable: a bus that has no authority denies as well.
	decision.set(polkitUnreachable)
	_, derr = gated.invoke(callMessage("TestSource", id))
	if !deniedByPolkit(derr) || !strings.Contains(fmt.Sprint(derr.Body), ActionManage) {
		t.Fatalf("TestSource with polkit unreachable: error = %v, want %s naming %s", derr, ErrorNotAuthorized, ActionManage)
	}
	nextAuthorization(t, calls)

	// A reply that is not the AuthorizationResult structure is reported as
	// such; it must not pass for an authorization.
	decision.set(polkitGarbles)
	_, derr = gated.invoke(callMessage("TestSource", id))
	if text := fmt.Sprint(derr.Body); !deniedByPolkit(derr) || !strings.Contains(text, "cannot be read") {
		t.Fatalf("TestSource with polkit answering in another shape: error = %v, want %s saying it cannot be read", derr, ErrorNotAuthorized)
	}
	nextAuthorization(t, calls)
	if n := probes.Load(); n != 1 {
		t.Errorf("the upstream was probed %d time(s) in total, want 1", n)
	}

	// Reads are not gated: they reach the method without any bus call.
	if _, derr := gated.invoke(callMessage("ListSources")); derr != nil {
		t.Errorf("ListSources with polkit unreachable: %v", derr)
	}
	wantNoBusCall(t, calls)
}

// TestBusModeWithoutPolkitServesMutations pins that a bus-mode gateway only
// consults polkit when the daemon turned it on; with it off the same
// mutation goes straight to the method.
func TestBusModeWithoutPolkitServesMutations(t *testing.T) {
	env := startEnv(t)
	var decision polkitDecision
	decision.set(polkitDenies)
	g, _ := startGated(t, env, &decision)
	g.polkitOn = false

	payload := validSourcePayload()
	var id uint32
	if ret, derr := g.invoke(callMessage("AddSource", marshalPayload(t, payload))); derr != nil {
		t.Fatalf("AddSource with polkit off: %v", derr)
	} else if id = ret[0].(uint32); id == 0 {
		t.Fatal("AddSource with polkit off returned no id")
	}
	listedSource(t, env, id)
}

// TestInstalledPolicyMatchesTheService pins the packaging side of the system
// bus gate to the code: the policy files name the user of the service unit,
// the bus name the daemon owns, the authority it asks and the sessions it
// lets through without a password.
func TestInstalledPolicyMatchesTheService(t *testing.T) {
	dist := filepath.Join("..", "..", "dist")

	unit, err := os.ReadFile(filepath.Join(dist, "systemd", "kleinia-llmgw.service"))
	if err != nil {
		t.Fatal(err)
	}
	var user string
	for _, line := range strings.Split(string(unit), "\n") {
		if v, ok := strings.CutPrefix(line, "User="); ok {
			user = v
		}
	}
	if user == "" {
		t.Fatal("the service unit does not say which user the daemon runs as")
	}

	// polkit answers a question about another identity only to root or to
	// an identity named as the action's owner; the daemon asks about its
	// callers, so each action must name the daemon's user.
	policy, err := os.ReadFile(filepath.Join(dist, "polkit", "io.kleinia.llmgw.policy"))
	if err != nil {
		t.Fatal(err)
	}
	var actions struct {
		Action []struct {
			Id      string `xml:"id,attr"`
			Allowed struct {
				Any      string `xml:"allow_any"`
				Inactive string `xml:"allow_inactive"`
				Active   string `xml:"allow_active"`
			} `xml:"defaults"`
			Annotate []struct {
				Key   string `xml:"key,attr"`
				Value string `xml:",chardata"`
			} `xml:"annotate"`
		} `xml:"action"`
	}
	if err := xml.Unmarshal(policy, &actions); err != nil {
		t.Fatalf("parse the polkit policy: %v", err)
	}
	// An active local session is trusted without a password, so the desktop
	// application never prompts; every other session authenticates as an
	// administrator.
	for _, a := range actions.Action {
		if d := a.Allowed; d.Active != "yes" || d.Any != "auth_admin" || d.Inactive != "auth_admin" {
			t.Errorf("polkit action %s allows any=%q inactive=%q active=%q (want auth_admin, auth_admin, yes)",
				a.Id, d.Any, d.Inactive, d.Active)
		}
	}
	owners := map[string][]string{}
	for _, a := range actions.Action {
		for _, an := range a.Annotate {
			if an.Key == "org.freedesktop.policykit.owner" {
				owners[a.Id] = strings.Fields(an.Value)
			}
		}
	}
	for _, action := range []string{ActionManage, ActionGrant} {
		if !slices.Contains(owners[action], "unix-user:"+user) {
			t.Errorf("polkit action %s does not name %s as an owner (owners: %v)", action, user, owners[action])
		}
	}

	// The bus policy must let that same user own the daemon's name, map a
	// caller to its pid and reach the authority.
	bus, err := os.ReadFile(filepath.Join(dist, "dbus", "io.kleinia.ModelGateway.conf"))
	if err != nil {
		t.Fatal(err)
	}
	var busPolicy struct {
		Policy []struct {
			User  string `xml:"user,attr"`
			Allow []struct {
				Own             string `xml:"own,attr"`
				SendDestination string `xml:"send_destination,attr"`
				SendMember      string `xml:"send_member,attr"`
			} `xml:"allow"`
		} `xml:"policy"`
	}
	if err := xml.Unmarshal(bus, &busPolicy); err != nil {
		t.Fatalf("parse the bus policy: %v", err)
	}
	var granted []string
	for _, p := range busPolicy.Policy {
		if p.User != user {
			continue
		}
		for _, a := range p.Allow {
			granted = append(granted, "own "+a.Own, "send "+a.SendDestination+"."+a.SendMember)
		}
	}
	for _, want := range []string{"own " + BusName, "send org.freedesktop.DBus.GetConnectionUnixProcessID", "send " + polkitAuthority + "."} {
		if !slices.Contains(granted, want) {
			t.Errorf("the bus policy does not let %s %q (it grants %v)", user, want, granted)
		}
	}
}
