package dbusapi

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"kleinia.io/llmgw/internal/pricer"
	"kleinia.io/llmgw/internal/router"
	"kleinia.io/llmgw/internal/store"
)

// testEnv is one p2p gateway plus a connected godbus client. Everything runs
// without a bus daemon: the client dials the daemon's unix socket directly.
type testEnv struct {
	g    *Gateway
	st   *store.Store
	rt   *router.Router
	cli  *dbus.Conn
	obj  dbus.BusObject
	sock string
}

func startEnv(t *testing.T) *testEnv {
	t.Helper()

	dir, err := os.MkdirTemp("", "llmgw-dbus-test-")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	rt := router.New(nil)
	refresh := func() {
		// Republish the store's sources into the router, as the daemon
		// does after every change made through the management plane.
		srcs, err := st.ListSources()
		if err != nil {
			return
		}
		var rs []router.Source
		for _, src := range srcs {
			maps, err := st.SourceModels(src.ID)
			if err != nil {
				continue
			}
			m := make(map[string]string, len(maps))
			for _, mm := range maps {
				m[mm.Alias] = mm.UpstreamModel
			}
			rs = append(rs, router.Source{
				ID: src.ID, Name: src.Name, Type: src.Type, BaseURL: src.BaseURL,
				APIKey: src.APIKey, Priority: src.Priority, Weight: src.Weight,
				Enabled: src.Enabled, Models: m,
			})
		}
		rt.Update(rs)
	}
	pr, err := pricer.LoadPrices(filepath.Join(dir, "prices.json"))
	if err != nil {
		t.Fatalf("load prices: %v", err)
	}

	// Keep the socket path short: unix sockets cap at ~104 bytes.
	sock := filepath.Join(os.TempDir(), fmt.Sprintf("llmgw-dbus-%d.sock", time.Now().UnixNano()))
	g, err := New(Options{
		Mode: "p2p", P2PPath: sock, Store: st, Router: rt,
		RefreshSources: refresh, HTTPAddr: "127.0.0.1:18484", Pricer: pr,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- g.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-runDone; err != nil {
			t.Errorf("Run: %v", err)
		}
		st.Close()
		os.RemoveAll(dir)
		os.Remove(sock)
	})

	// Connect once the listener takes connections, failing fast if Run died.
	// The socket node appears when it is bound, a hair before it listens, so
	// a dial that finds no node yet or is refused is retried until the
	// deadline.
	var cli *dbus.Conn
	deadline := time.Now().Add(5 * time.Second)
	for {
		cli, err = dbus.Connect("unix:path=" + sock)
		if err == nil {
			break
		}
		select {
		case err := <-runDone:
			t.Fatalf("gateway exited: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("client connect (handshake/Hello): %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Cleanup(func() { cli.Close() })
	return &testEnv{g: g, st: st, rt: rt, cli: cli, obj: cli.Object(BusName, Path), sock: sock}
}

func call(t *testing.T, env *testEnv, method string, args ...any) *dbus.Call {
	t.Helper()
	call := env.obj.Call(method, 0, args...)
	if call.Err != nil {
		t.Fatalf("%s: %v", method, call.Err)
	}
	return call
}

// asDBusError extracts the D-Bus error err carries. godbus hands out errors
// that crossed the wire as dbus.Error values and locally made ones as
// pointers, so both spellings are accepted.
func asDBusError(err error) (dbus.Error, bool) {
	var perr *dbus.Error
	if errors.As(err, &perr) {
		return *perr, true
	}
	var verr dbus.Error
	if errors.As(err, &verr) {
		return verr, true
	}
	return dbus.Error{}, false
}

// expectDBusError calls method and requires it to fail with the named
// D-Bus error whose message contains want.
func expectDBusError(t *testing.T, env *testEnv, method string, args []any, name, want string) {
	t.Helper()
	err := env.obj.Call(method, 0, args...).Err
	if err == nil {
		t.Fatalf("%s succeeded, want error %s containing %q", method, name, want)
	}
	derr, ok := asDBusError(err)
	if !ok {
		t.Fatalf("%s: error %v is %T, want dbus.Error", method, err, err)
	}
	if derr.Name != name {
		t.Errorf("%s: error name = %s, want %s", method, derr.Name, name)
	}
	if msg := fmt.Sprint(derr.Body...); !strings.Contains(msg, want) {
		t.Errorf("%s: error message = %q, want it to contain %q", method, msg, want)
	}
}

const errInvalidArgs = "org.freedesktop.DBus.Error.InvalidArgs"

// listJSON calls a method whose single return value is a JSON array and
// returns the decoded objects.
func listJSON(t *testing.T, env *testEnv, method string, args ...any) []map[string]any {
	t.Helper()
	var arr []string
	if err := call(t, env, method, args...).Store(&arr); err != nil {
		t.Fatalf("%s: store reply: %v", method, err)
	}
	return decodeJSONList(t, method, arr)
}

// decodeJSONList decodes the JSON strings a method hands out as an array of
// objects.
func decodeJSONList(t *testing.T, method string, arr []string) []map[string]any {
	t.Helper()
	out := make([]map[string]any, 0, len(arr))
	for _, s := range arr {
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatalf("%s: bad json %q: %v", method, s, err)
		}
		out = append(out, m)
	}
	return out
}

func TestSourcesLifecycle(t *testing.T) {
	env := startEnv(t)

	add := `{"name":"primary","type":"openai","base_url":"http://127.0.0.1:9/v1",` +
		`"api_key":"sk-upstream-secret","models":[{"alias":"model-a","upstream":"model-a"},` +
		`{"alias":"model-b","upstream":"model-b"}],"priority":3,"weight":5}`
	var id uint32
	call(t, env, "io.kleinia.Sources1.AddSource", add).Store(&id)
	if id == 0 {
		t.Fatal("AddSource returned id 0")
	}

	srcs := listJSON(t, env, "io.kleinia.Sources1.ListSources")
	if len(srcs) != 1 {
		t.Fatalf("ListSources: got %d sources, want 1", len(srcs))
	}
	s := srcs[0]
	if s["has_key"] != true {
		t.Errorf("has_key = %v, want true", s["has_key"])
	}
	if _, leaked := s["api_key"]; leaked {
		t.Error("ListSources leaked api_key")
	}
	if s["base_url"] != "http://127.0.0.1:9/v1" || s["priority"] != float64(3) {
		t.Errorf("unexpected source fields: %v", s)
	}
	models, _ := s["models"].([]any)
	if len(models) != 2 || models[0].(map[string]any)["alias"] != "model-a" {
		t.Errorf("models = %v", s["models"])
	}
	health, _ := s["health"].(map[string]any)
	if health["state"] != "ok" {
		t.Errorf("health.state = %v, want ok", health["state"])
	}

	// SetWeight persists and is visible in ListSources.
	call(t, env, "io.kleinia.Sources1.SetWeight", id, int32(42))
	srcs = listJSON(t, env, "io.kleinia.Sources1.ListSources")
	if srcs[0]["weight"] != float64(42) {
		t.Errorf("weight after SetWeight = %v, want 42", srcs[0]["weight"])
	}

	// Unknown ids must error, not silently succeed.
	if err := env.obj.Call("io.kleinia.Sources1.SetWeight", 0, uint32(9999), int32(1)).Err; err == nil {
		t.Error("SetWeight on unknown id unexpectedly succeeded")
	}

	call(t, env, "io.kleinia.Sources1.RemoveSource", id)
	srcs = listJSON(t, env, "io.kleinia.Sources1.ListSources")
	if len(srcs) != 0 {
		t.Fatalf("RemoveSource left %d sources", len(srcs))
	}
}

func TestTestSourceLive(t *testing.T) {
	env := startEnv(t)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-up" {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"model-a"},{"id":"model-b"}]}`)
	}))
	defer ts.Close()

	add := fmt.Sprintf(`{"name":"live","type":"openai","base_url":%q,"api_key":"sk-up",`+
		`"models":[{"alias":"model-a","upstream":"model-a"}]}`, ts.URL)
	var id uint32
	call(t, env, "io.kleinia.Sources1.AddSource", add).Store(&id)

	var raw string
	call(t, env, "io.kleinia.Sources1.TestSource", id).Store(&raw)
	var res map[string]any
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("TestSource json: %v", err)
	}
	if res["ok"] != true {
		t.Errorf("ok = %v (raw %s)", res["ok"], raw)
	}
	if res["model_count"] != float64(2) {
		t.Errorf("model_count = %v, want 2", res["model_count"])
	}
	if res["error"] != "" {
		t.Errorf("error = %v", res["error"])
	}
}

func TestKeysLifecycle(t *testing.T) {
	env := startEnv(t)

	var (
		secret string
		kid    uint32
	)
	call(t, env, "io.kleinia.Keys1.IssueKey", "app1",
		`{"models":"*","rpm":10,"daily_tokens":1000000}`).Store(&secret, &kid)
	if !strings.HasPrefix(secret, "sk-kln-") {
		t.Fatalf("secret %q lacks sk-kln- prefix", secret)
	}
	if kid == 0 {
		t.Fatal("IssueKey returned id 0")
	}

	keys := listJSON(t, env, "io.kleinia.Keys1.ListKeys")
	if len(keys) != 1 {
		t.Fatalf("ListKeys: got %d keys, want 1", len(keys))
	}
	k := keys[0]
	if k["name"] != "app1" || k["suspended"] != false || k["rpm"] != float64(10) {
		t.Errorf("key fields wrong: %v", k)
	}
	for _, leaked := range []string{"secret", "key"} {
		if _, ok := k[leaked]; ok {
			t.Errorf("ListKeys leaked field %q", leaked)
		}
	}

	call(t, env, "io.kleinia.Keys1.SuspendKey", "app1")
	keys = listJSON(t, env, "io.kleinia.Keys1.ListKeys")
	if keys[0]["suspended"] != true {
		t.Errorf("suspended after SuspendKey = %v", keys[0]["suspended"])
	}

	// UpdateKey: change models + tpm, clear rpm (0 → unlimited), detach-less
	// AID binding applied; absent daily_tokens keeps its value.
	call(t, env, "io.kleinia.Keys1.UpdateKey", "app1",
		`{"models":"m1,m2","rpm":0,"tpm":5000,"aid":"aid-1"}`)
	keys = listJSON(t, env, "io.kleinia.Keys1.ListKeys")
	k = keys[0]
	if k["models"] != "m1,m2" || k["rpm"] != nil || k["tpm"] != float64(5000) ||
		k["daily_tokens"] != float64(1000000) || k["aid"] != "aid-1" {
		t.Errorf("key fields after UpdateKey wrong: %v", k)
	}

	call(t, env, "io.kleinia.Keys1.ResumeKey", "app1")
	keys = listJSON(t, env, "io.kleinia.Keys1.ListKeys")
	if keys[0]["suspended"] != false {
		t.Errorf("suspended after ResumeKey = %v", keys[0]["suspended"])
	}

	call(t, env, "io.kleinia.Keys1.RevokeKey", "app1")
	keys = listJSON(t, env, "io.kleinia.Keys1.ListKeys")
	if keys[0]["enabled"] != false || keys[0]["revoked_at"] == "" {
		t.Errorf("key not revoked: %v", keys[0])
	}
}

func TestUsage(t *testing.T) {
	env := startEnv(t)

	var (
		secret string
		kid    uint32
	)
	call(t, env, "io.kleinia.Keys1.IssueKey", "app1", `{"rpm":10}`).Store(&secret, &kid)
	var srcID uint32
	call(t, env, "io.kleinia.Sources1.AddSource",
		`{"name":"primary","type":"openai","base_url":"http://127.0.0.1:9/v1","api_key":"k",`+
			`"models":[{"alias":"model-a","upstream":"model-a"}]}`).Store(&srcID)

	now := time.Now().UTC().Format(time.RFC3339Nano)
	rows := []store.UsageRow{
		{TS: now, KeyID: int64(kid), KeyName: "app1", SourceID: int64(srcID), SourceName: "primary",
			ClientFormat: "chat", ModelAlias: "model-a", UpstreamModel: "model-a",
			In: 100, Out: 50, Status: 200, LatencyMS: 42},
		{TS: now, KeyID: int64(kid), KeyName: "app1", SourceID: int64(srcID), SourceName: "primary",
			ClientFormat: "chat", ModelAlias: "model-a", UpstreamModel: "model-a",
			In: 30, Out: 20, Status: 200},
		{TS: now, KeyName: "agent", AID: "agent-1", ClientFormat: "anthropic",
			ModelAlias: "model-a", UpstreamModel: "model-a", In: 10, Out: 5, Status: 200},
	}
	for _, r := range rows {
		if err := env.st.InsertUsage(r); err != nil {
			t.Fatalf("InsertUsage: %v", err)
		}
	}

	var sums []string
	call(t, env, "io.kleinia.Usage1.Summary", "2000-01-01T00:00:00Z").Store(&sums)
	if len(sums) != 4 {
		t.Fatalf("Summary: got %d arrays, want 4 (by_key, by_model, by_source, by_aid)", len(sums))
	}
	for i, name := range []string{"by_key", "by_model", "by_source", "by_aid"} {
		var aggs []map[string]any
		if err := json.Unmarshal([]byte(sums[i]), &aggs); err != nil || len(aggs) == 0 {
			t.Errorf("%s = %q (err %v): want a non-empty aggregate array", name, sums[i], err)
		}
	}

	var recent []string
	call(t, env, "io.kleinia.Usage1.Recent", uint32(2)).Store(&recent)
	if len(recent) != 2 {
		t.Fatalf("Recent(2): got %d rows", len(recent))
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(recent[0]), &row); err != nil {
		t.Fatalf("Recent row json: %v", err)
	}
	if row["aid"] != "agent-1" || row["key_name"] != "agent" || row["model_alias"] != "model-a" {
		t.Errorf("newest row fields wrong: %v", row)
	}

	var winRaw string
	call(t, env, "io.kleinia.Usage1.KeyWindows", "key:app1").Store(&winRaw)
	var win struct {
		RPM    float64 `json:"rpm"`
		TPM    float64 `json:"tpm"`
		Daily  float64 `json:"daily"`
		Limits struct {
			RPM         *int64 `json:"rpm"`
			DailyTokens *int64 `json:"daily_tokens"`
		} `json:"limits"`
	}
	if err := json.Unmarshal([]byte(winRaw), &win); err != nil {
		t.Fatalf("KeyWindows json: %v", err)
	}
	if win.RPM != 2 || win.TPM != 200 || win.Daily != 200 {
		t.Errorf("windows = %+v, want rpm 2 tpm 200 daily 200", win)
	}
	if win.Limits.RPM == nil || *win.Limits.RPM != 10 {
		t.Errorf("limits.rpm = %+v, want 10", win.Limits.RPM)
	}

	// aid: windows resolve without a bound key row (limits null).
	var aidWinRaw string
	call(t, env, "io.kleinia.Usage1.KeyWindows", "aid:agent-1").Store(&aidWinRaw)
	if !strings.Contains(aidWinRaw, `"daily":15`) {
		t.Errorf("aid window = %s, want daily 15", aidWinRaw)
	}

	// Bad ident → InvalidArgs.
	if err := env.obj.Call("io.kleinia.Usage1.KeyWindows", 0, "bogus:x").Err; err == nil {
		t.Error("KeyWindows accepted a malformed ident")
	}
}

func TestQuotaWarningSignal(t *testing.T) {
	env := startEnv(t)

	sigCh := make(chan *dbus.Signal, 4)
	env.cli.Signal(sigCh)

	// Emit from a foreign goroutine (the HTTP path does the same).
	go env.g.EmitQuotaWarning("key:app1", "daily", 0.87)

	select {
	case sig := <-sigCh:
		if sig.Name != "io.kleinia.Quota1.QuotaWarning" {
			t.Fatalf("signal name = %s", sig.Name)
		}
		if got := sig.Body[0].(string); got != "key:app1" {
			t.Errorf("ident = %q", got)
		}
		if got := sig.Body[1].(string); got != "daily" {
			t.Errorf("window = %q", got)
		}
		if got := sig.Body[2].(float64); got != 0.87 {
			t.Errorf("pct = %v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("QuotaWarning signal not received")
	}
}

func TestManagerProperties(t *testing.T) {
	env := startEnv(t)

	var v dbus.Variant
	call(t, env, "org.freedesktop.DBus.Properties.Get",
		"io.kleinia.Manager1", "Version").Store(&v)
	if got, ok := v.Value().(uint32); !ok || got != 2 {
		t.Errorf("Version = %#v, want uint32(2)", v.Value())
	}

	var props map[string]dbus.Variant
	call(t, env, "org.freedesktop.DBus.Properties.GetAll",
		"io.kleinia.Manager1").Store(&props)
	if got := props["Backend"].Value(); got != "real" {
		t.Errorf("Backend = %v", got)
	}
	if got := props["HTTPAddr"].Value(); got != "127.0.0.1:18484" {
		t.Errorf("HTTPAddr = %v", got)
	}

	// Unknown property → InvalidArgs, not a crash.
	if err := env.obj.Call("org.freedesktop.DBus.Properties.Get", 0,
		"io.kleinia.Manager1", "Nope").Err; err == nil {
		t.Error("Get of unknown property succeeded")
	}

	// Introspection smoke: enough XML for a GUI to discover the surface.
	var xml string
	call(t, env, "org.freedesktop.DBus.Introspectable.Introspect").Store(&xml)
	for _, want := range []string{
		"io.kleinia.Sources1", "io.kleinia.Keys1", "io.kleinia.Usage1",
		"SourceHealthChanged", "QuotaWarning",
	} {
		if !strings.Contains(xml, want) {
			t.Errorf("introspection XML missing %q:\n%s", want, xml)
		}
	}
}

func TestHistogramAndStatsMethods(t *testing.T) {
	env := startEnv(t)
	now := time.Now().UTC()
	for _, r := range []store.UsageRow{
		{TS: now.Add(-30 * time.Minute).Format(time.RFC3339Nano), KeyName: "a",
			ModelAlias: "model-a", In: 100, Out: 50, LatencyMS: 800, Status: 200},
		{TS: now.Add(-3 * time.Hour).Format(time.RFC3339Nano), KeyName: "b",
			ModelAlias: "model-a", In: 5, Out: 5, LatencyMS: 500, Status: 429},
	} {
		if err := env.st.InsertUsage(r); err != nil {
			t.Fatalf("InsertUsage: %v", err)
		}
	}
	since := now.Add(-24 * time.Hour).Format(time.RFC3339)

	var buckets []string
	if err := env.obj.Call(ifaceUsage+".Histogram", 0,
		since, "hour", "key_name").Store(&buckets); err != nil {
		t.Fatalf("Histogram: %v", err)
	}
	if len(buckets) != 2 {
		t.Fatalf("histogram buckets = %v", buckets)
	}
	var hb store.HistBucket
	if err := json.Unmarshal([]byte(buckets[0]), &hb); err != nil {
		t.Fatalf("bucket json: %v", err)
	}
	if hb.Group == "" {
		t.Fatalf("dimension slice missing group: %+v", hb)
	}

	var statsJSON string
	if err := env.obj.Call(ifaceUsage+".Stats", 0, since).Store(&statsJSON); err != nil {
		t.Fatalf("Stats: %v", err)
	}
	var st store.Stats
	if err := json.Unmarshal([]byte(statsJSON), &st); err != nil {
		t.Fatalf("stats json: %v", err)
	}
	if st.Requests != 2 || st.In != 105 || st.LatencyP50MS != 500 || st.LatencyP95MS != 800 {
		t.Fatalf("stats = %+v", st)
	}
	if st.ErrorRate < 0.49 || st.ErrorRate > 0.51 {
		t.Fatalf("error rate = %v; want 0.5", st.ErrorRate)
	}

	if err := env.obj.Call(ifaceUsage+".Histogram", 0,
		since, "week", "").Err; err == nil {
		t.Fatal("week bucket accepted")
	}
}

func TestPrices(t *testing.T) {
	env := startEnv(t)

	call(t, env, "io.kleinia.Models1.SetPrice", "model-a",
		`{"input_per_mtok":0.14,"output_per_mtok":0.42,
		  "cache_read_per_mtok":0.014,"cache_write_per_mtok":0.175}`)
	call(t, env, "io.kleinia.Models1.SetPrice", "model-b",
		`{"input_per_mtok":1.0,"output_per_mtok":2.0}`)

	list := listJSON(t, env, "io.kleinia.Models1.ListPrices")
	if len(list) != 2 {
		t.Fatalf("ListPrices: got %d, want 2", len(list))
	}
	if list[0]["alias"] != "model-a" ||
		list[0]["input_per_mtok"] != float64(0.14) ||
		list[0]["output_per_mtok"] != float64(0.42) ||
		list[0]["cache_read_per_mtok"] != float64(0.014) ||
		list[0]["cache_write_per_mtok"] != float64(0.175) {
		t.Errorf("model-a entry wrong: %v", list[0])
	}
	// A component without a price is absent from the JSON on the wire
	if _, ok := list[1]["cache_read_per_mtok"]; ok {
		t.Errorf("model-b should not carry cache components: %v", list[1])
	}

	// Negative and empty prices are rejected
	if err := env.obj.Call("io.kleinia.Models1.SetPrice", 0,
		"model-x", `{"input_per_mtok":-1}`).Err; err == nil {
		t.Error("negative price accepted")
	}
	if err := env.obj.Call("io.kleinia.Models1.SetPrice", 0,
		"model-x", `{}`).Err; err == nil {
		t.Error("empty price accepted")
	}

	call(t, env, "io.kleinia.Models1.RemovePrice", "model-a")
	list = listJSON(t, env, "io.kleinia.Models1.ListPrices")
	if len(list) != 1 || list[0]["alias"] != "model-b" {
		t.Fatalf("ListPrices after remove = %v", list)
	}
}

func TestLogsPage(t *testing.T) {
	env := startEnv(t)
	st := env.st

	now := time.Now().UTC()
	for i := 0; i < 7; i++ {
		ts := now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339Nano)
		status := 200
		ekind := ""
		if i == 3 {
			status, ekind = 500, "upstream"
		}
		if err := st.InsertUsage(store.UsageRow{TS: ts, ReqID: fmt.Sprintf("req-%d", i),
			KeyName: "app1", ModelAlias: "model-a", SourceName: "primary",
			In: 10, Out: 5, Status: status, ErrorKind: ekind}); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	since := now.Add(-time.Hour).Format(time.RFC3339)
	var rows []string
	var total uint32
	call(t, env, "io.kleinia.Usage1.Logs", since, uint32(0), uint32(3), "").
		Store(&rows, &total)
	if total != 7 || len(rows) != 3 {
		t.Fatalf("Logs page1: rows=%d total=%d, want 3/7", len(rows), total)
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(rows[0]), &first); err != nil {
		t.Fatalf("row json: %v", err)
	}
	if first["req_id"] != "req-0" || first["key_name"] != "app1" {
		t.Fatalf("newest row wrong: %v", first)
	}
	// Error filter
	onlyErr := true
	call(t, env, "io.kleinia.Usage1.Logs", since, uint32(0), uint32(50),
		fmt.Sprintf("{\"errors\":%t}", onlyErr)).Store(&rows, &total)
	if total != 1 || len(rows) != 1 {
		t.Fatalf("Logs errors: rows=%d total=%d, want 1/1", len(rows), total)
	}
	// Search
	call(t, env, "io.kleinia.Usage1.Logs", since, uint32(0), uint32(50),
		`{"search":"upstream"}`).Store(&rows, &total)
	if total != 1 {
		t.Fatalf("Logs search total=%d, want 1", total)
	}
}

// ---------------------------------------------------------------------------
// Source validation
// ---------------------------------------------------------------------------

// validSourcePayload is the AddSource payload every variation starts from.
func validSourcePayload() map[string]any {
	return map[string]any{
		"name":     "primary",
		"type":     "openai",
		"base_url": "http://127.0.0.1:9/v1",
		"api_key":  "sk-upstream-secret",
		"models":   []any{map[string]any{"alias": "model-a", "upstream": "model-a"}},
	}
}

// marshalPayload renders a payload as the JSON string a method takes.
func marshalPayload(t *testing.T, m map[string]any) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return string(b)
}

// listedSource finds the source with the given id in ListSources.
func listedSource(t *testing.T, env *testEnv, id uint32) map[string]any {
	t.Helper()
	for _, s := range listJSON(t, env, "io.kleinia.Sources1.ListSources") {
		if uint32(s["id"].(float64)) == id {
			return s
		}
	}
	t.Fatalf("source %d is not listed", id)
	return nil
}

func TestAddSourceRejectsInvalidPayloads(t *testing.T) {
	env := startEnv(t)

	for _, tc := range []struct {
		name    string
		change  func(m map[string]any)
		wantErr string
	}{
		{"blank name", func(m map[string]any) { m["name"] = " \t " },
			"name must not be empty"},
		{"missing name", func(m map[string]any) { delete(m, "name") },
			"name must not be empty"},
		{"unknown type", func(m map[string]any) { m["type"] = "openaix" },
			`type must be one of openai, openai-responses, anthropic (got "openaix")`},
		{"missing type", func(m map[string]any) { delete(m, "type") },
			`type must be one of openai, openai-responses, anthropic (got "")`},
		{"url without scheme", func(m map[string]any) { m["base_url"] = "127.0.0.1:9/v1" },
			"base_url must start with http:// or https://"},
		{"non-http scheme", func(m map[string]any) { m["base_url"] = "ftp://upstream.test/v1" },
			"base_url must start with http:// or https://"},
		{"url with userinfo", func(m map[string]any) { m["base_url"] = "https://user:secret@upstream.test/v1" },
			"base_url must not contain a username or password"},
		{"url without host", func(m map[string]any) { m["base_url"] = "http:///v1" },
			"base_url must include a host"},
		{"empty url", func(m map[string]any) { m["base_url"] = "" },
			"base_url must not be empty"},
		{"negative priority", func(m map[string]any) { m["priority"] = -1 },
			"priority must not be negative (got -1)"},
		{"negative weight", func(m map[string]any) { m["weight"] = -2 },
			"weight must not be negative (got -2)"},
		{"empty model list", func(m map[string]any) { m["models"] = []any{} },
			"at least one model is required"},
		{"missing model list", func(m map[string]any) { delete(m, "models") },
			"at least one model is required"},
		{"blank alias", func(m map[string]any) {
			m["models"] = []any{map[string]any{"alias": " ", "upstream": "m"}}
		}, "model 1: alias must not be empty"},
		{"blank upstream", func(m map[string]any) {
			m["models"] = []any{map[string]any{"alias": "a", "upstream": " "}}
		}, `model "a": upstream model must not be empty`},
		{"duplicate alias", func(m map[string]any) {
			m["models"] = []any{
				map[string]any{"alias": "a", "upstream": "m1"},
				map[string]any{"alias": " a ", "upstream": "m2"},
			}
		}, `model alias "a" is listed twice`},
		{"priority as text", func(m map[string]any) { m["priority"] = "3" },
			"priority must be a whole number (got string)"},
		{"enabled as text", func(m map[string]any) { m["enabled"] = "yes" },
			"enabled must be true or false (got string)"},
		{"models as text", func(m map[string]any) { m["models"] = "model-a" },
			"models must be a list (got string)"},
		{"alias as number", func(m map[string]any) {
			m["models"] = []any{map[string]any{"alias": 5, "upstream": "m"}}
		}, "models.0.alias must be a string (got number)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := validSourcePayload()
			tc.change(payload)
			expectDBusError(t, env, "io.kleinia.Sources1.AddSource",
				[]any{marshalPayload(t, payload)}, errInvalidArgs, tc.wantErr)
			if srcs := listJSON(t, env, "io.kleinia.Sources1.ListSources"); len(srcs) != 0 {
				t.Fatalf("a rejected payload was stored: %v", srcs)
			}
		})
	}

	expectDBusError(t, env, "io.kleinia.Sources1.AddSource", []any{"{not json"},
		errInvalidArgs, "AddSource: bad json")
}

func TestAddSourceAcceptsValidPayloads(t *testing.T) {
	env := startEnv(t)

	// Every source type goes through, and so does a keyless upstream.
	var ids []uint32
	for i, typ := range sourceTypes {
		payload := validSourcePayload()
		payload["name"] = fmt.Sprintf("src-%d", i)
		payload["type"] = typ
		payload["api_key"] = ""
		delete(payload, "priority")
		delete(payload, "weight")
		var id uint32
		call(t, env, "io.kleinia.Sources1.AddSource", marshalPayload(t, payload)).Store(&id)
		ids = append(ids, id)
	}
	// Fields are stored trimmed, and zero priority and weight are valid.
	payload := validSourcePayload()
	payload["name"] = "  spaced  "
	payload["priority"], payload["weight"] = 0, 0
	payload["models"] = []any{map[string]any{"alias": " model-b ", "upstream": " upstream-b "}}
	var spaced uint32
	call(t, env, "io.kleinia.Sources1.AddSource", marshalPayload(t, payload)).Store(&spaced)

	for i, typ := range sourceTypes {
		s := listedSource(t, env, ids[i])
		if s["type"] != typ {
			t.Errorf("source %d: type = %v, want %s", ids[i], s["type"], typ)
		}
		if s["has_key"] != false {
			t.Errorf("source %d: has_key = %v, want false for an empty api_key", ids[i], s["has_key"])
		}
	}
	s := listedSource(t, env, spaced)
	models, _ := s["models"].([]any)
	if s["name"] != "spaced" || s["priority"] != float64(0) || s["weight"] != float64(0) {
		t.Errorf("spaced source fields = %v", s)
	}
	if len(models) != 1 || models[0].(map[string]any)["alias"] != "model-b" ||
		models[0].(map[string]any)["upstream"] != "upstream-b" {
		t.Errorf("spaced source models = %v", s["models"])
	}
}

func TestAddSourceHonoursEnabled(t *testing.T) {
	env := startEnv(t)

	for _, tc := range []struct {
		name    string
		payload string
		want    bool
	}{
		{"absent means enabled",
			`{"name":"a","type":"openai","base_url":"http://127.0.0.1:9","models":[{"alias":"m","upstream":"m"}]}`,
			true},
		{"explicit true",
			`{"name":"b","type":"openai","base_url":"http://127.0.0.1:9","models":[{"alias":"m","upstream":"m"}],"enabled":true}`,
			true},
		{"explicit false",
			`{"name":"c","type":"openai","base_url":"http://127.0.0.1:9","models":[{"alias":"m","upstream":"m"}],"enabled":false}`,
			false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var id uint32
			call(t, env, "io.kleinia.Sources1.AddSource", tc.payload).Store(&id)
			if got := listedSource(t, env, id)["enabled"]; got != tc.want {
				t.Errorf("enabled = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUpdateSourceRejectsInvalidPatches(t *testing.T) {
	env := startEnv(t)

	var id uint32
	call(t, env, "io.kleinia.Sources1.AddSource", marshalPayload(t, validSourcePayload())).Store(&id)

	for _, tc := range []struct{ name, patch, wantErr string }{
		{"blank name", `{"name":" "}`, "name must not be empty"},
		{"unknown type", `{"type":"openai-chat"}`,
			`type must be one of openai, openai-responses, anthropic (got "openai-chat")`},
		{"url with userinfo", `{"base_url":"https://ak@upstream.test"}`,
			"base_url must not contain a username or password"},
		{"negative priority", `{"priority":-1}`, "priority must not be negative (got -1)"},
		{"negative weight", `{"weight":-1}`, "weight must not be negative (got -1)"},
		{"empty model list", `{"models":[]}`, "at least one model is required"},
		{"duplicate alias", `{"models":[{"alias":"a","upstream":"m1"},{"alias":"a","upstream":"m2"}]}`,
			`model alias "a" is listed twice`},
		{"blank upstream", `{"models":[{"alias":"a","upstream":""}]}`,
			`model "a": upstream model must not be empty`},
		{"weight as text", `{"weight":"1"}`, "weight must be a whole number (got string)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectDBusError(t, env, "io.kleinia.Sources1.UpdateSource",
				[]any{id, tc.patch}, errInvalidArgs, tc.wantErr)
		})
	}
	expectDBusError(t, env, "io.kleinia.Sources1.UpdateSource", []any{id, "{not json"},
		errInvalidArgs, "UpdateSource: bad json")
	expectDBusError(t, env, "io.kleinia.Sources1.UpdateSource", []any{uint32(9999), `{"name":"x"}`},
		errInvalidArgs, "UpdateSource: no source 9999")

	// None of the rejected patches changed the source.
	s := listedSource(t, env, id)
	models, _ := s["models"].([]any)
	if s["name"] != "primary" || s["type"] != "openai" || s["base_url"] != "http://127.0.0.1:9/v1" ||
		s["priority"] != float64(0) || s["weight"] != float64(0) || len(models) != 1 {
		t.Errorf("a rejected patch changed the source: %v", s)
	}

	// The record is checked as it will be stored, so a patch that leaves a
	// field alone still needs that field to be valid: this source's type is
	// not, and even an unrelated change is refused until it is fixed.
	broken, err := env.st.AddSource(store.Source{Name: "broken", Type: "openai-chat",
		BaseURL: "http://127.0.0.1:9/v1", Enabled: true},
		[]store.ModelMapping{{Alias: "m", UpstreamModel: "m"}})
	if err != nil {
		t.Fatalf("store broken source: %v", err)
	}
	expectDBusError(t, env, "io.kleinia.Sources1.UpdateSource",
		[]any{uint32(broken), `{"enabled":false}`}, errInvalidArgs,
		`type must be one of openai, openai-responses, anthropic (got "openai-chat")`)
	call(t, env, "io.kleinia.Sources1.UpdateSource", uint32(broken), `{"enabled":false,"type":"anthropic"}`)
	if s := listedSource(t, env, uint32(broken)); s["type"] != "anthropic" || s["enabled"] != false {
		t.Errorf("broken source after the fixing patch = %v", s)
	}

	// A valid patch applies: values are stored trimmed and api_key "" clears
	// the stored key.
	call(t, env, "io.kleinia.Sources1.UpdateSource", id,
		`{"name":" renamed ","priority":7,"weight":0,"enabled":false,"api_key":""}`)
	s = listedSource(t, env, id)
	if s["name"] != "renamed" || s["priority"] != float64(7) || s["weight"] != float64(0) ||
		s["enabled"] != false || s["has_key"] != false {
		t.Errorf("source after a valid patch = %v", s)
	}
}

func TestSetPriorityAndWeightRejectNegatives(t *testing.T) {
	env := startEnv(t)

	var id uint32
	call(t, env, "io.kleinia.Sources1.AddSource", marshalPayload(t, validSourcePayload())).Store(&id)

	expectDBusError(t, env, "io.kleinia.Sources1.SetPriority", []any{id, int32(-1)},
		errInvalidArgs, "priority must not be negative (got -1)")
	expectDBusError(t, env, "io.kleinia.Sources1.SetWeight", []any{id, int32(-5)},
		errInvalidArgs, "weight must not be negative (got -5)")
	expectDBusError(t, env, "io.kleinia.Sources1.SetPriority", []any{uint32(9999), int32(1)},
		errInvalidArgs, "SetPriority: no source 9999")
	if s := listedSource(t, env, id); s["priority"] != float64(0) || s["weight"] != float64(0) {
		t.Errorf("a rejected value was stored: %v", s)
	}

	call(t, env, "io.kleinia.Sources1.SetPriority", id, int32(4))
	call(t, env, "io.kleinia.Sources1.SetWeight", id, int32(0))
	if s := listedSource(t, env, id); s["priority"] != float64(4) || s["weight"] != float64(0) {
		t.Errorf("priority/weight after SetPriority/SetWeight = %v", s)
	}
}

// ---------------------------------------------------------------------------
// Key validation
// ---------------------------------------------------------------------------

func TestIssueKeyRejectsInvalidLimits(t *testing.T) {
	env := startEnv(t)

	for _, tc := range []struct{ name, app, limits, wantErr string }{
		{"blank name", "  ", "", "name must not be empty"},
		{"empty models entry", "app", `{"models":"a,,b"}`, `models has an empty entry (got "a,,b")`},
		{"duplicate model", "app", `{"models":"a,b,a"}`, `models lists "a" twice`},
		{"star next to aliases", "app", `{"models":"*,a"}`,
			`models cannot combine "*" with named aliases (got "*,a")`},
		{"negative rpm", "app", `{"rpm":-1}`, "rpm must not be negative (got -1)"},
		{"negative tpm", "app", `{"tpm":-5}`, "tpm must not be negative (got -5)"},
		{"negative daily tokens", "app", `{"daily_tokens":-1}`,
			"daily_tokens must not be negative (got -1)"},
		{"rpm as text", "app", `{"rpm":"10"}`, "rpm must be a whole number (got string)"},
		{"limits not json", "app", "{nope", "IssueKey: bad json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectDBusError(t, env, "io.kleinia.Keys1.IssueKey",
				[]any{tc.app, tc.limits}, errInvalidArgs, tc.wantErr)
		})
	}
	if keys := listJSON(t, env, "io.kleinia.Keys1.ListKeys"); len(keys) != 0 {
		t.Fatalf("a rejected key was created: %v", keys)
	}
}

func TestIssueKeyNormalisesLimits(t *testing.T) {
	env := startEnv(t)

	var (
		secret string
		kid    uint32
	)
	call(t, env, "io.kleinia.Keys1.IssueKey", "  app1  ",
		`{"models":" a , b ","rpm":0,"tpm":0,"daily_tokens":0,"aid":"  agent-1  "}`).Store(&secret, &kid)
	k := listJSON(t, env, "io.kleinia.Keys1.ListKeys")[0]
	if k["name"] != "app1" || k["models"] != "a,b" || k["aid"] != "agent-1" {
		t.Errorf("key fields = %v", k)
	}
	// 0 is unlimited and is stored as such (null on the wire).
	for _, lim := range []string{"rpm", "tpm", "daily_tokens"} {
		if v, present := k[lim]; !present || v != nil {
			t.Errorf("%s = %v, want null (unlimited)", lim, v)
		}
	}
}

func TestIssueKeyRefusesBoundAID(t *testing.T) {
	env := startEnv(t)

	var (
		secret string
		kid    uint32
	)
	call(t, env, "io.kleinia.Keys1.IssueKey", "app1", `{"aid":"agent-1"}`).Store(&secret, &kid)
	call(t, env, "io.kleinia.Keys1.IssueKey", "app2", `{"aid":"agent-2"}`).Store(&secret, &kid)

	// An identity is bound to one key, whichever way the binding is asked
	// for; the refused call leaves nothing behind.
	expectDBusError(t, env, "io.kleinia.Keys1.IssueKey", []any{"app3", `{"aid":" agent-1 "}`},
		errInvalidArgs, `aid "agent-1" is already bound to key "app1"`)
	expectDBusError(t, env, "io.kleinia.Keys1.UpdateKey", []any{"app2", `{"aid":"agent-1"}`},
		errInvalidArgs, `aid "agent-1" is already bound to key "app1"`)
	keys := listJSON(t, env, "io.kleinia.Keys1.ListKeys")
	if len(keys) != 2 || keys[0]["name"] != "app1" || keys[1]["name"] != "app2" {
		t.Fatalf("keys after refused bindings = %v", keys)
	}

	// Naming the aid the key already holds is not a conflict.
	call(t, env, "io.kleinia.Keys1.UpdateKey", "app1", `{"aid":"agent-1"}`)

	// Detaching an identity frees it for the next key; aid is trimmed.
	call(t, env, "io.kleinia.Keys1.UpdateKey", "app1", `{"aid":""}`)
	call(t, env, "io.kleinia.Keys1.IssueKey", "app3", `{"aid":" agent-1 "}`).Store(&secret, &kid)
	keys = listJSON(t, env, "io.kleinia.Keys1.ListKeys")
	if len(keys) != 3 || keys[0]["aid"] != "" || keys[1]["aid"] != "agent-2" ||
		keys[2]["name"] != "app3" || keys[2]["aid"] != "agent-1" {
		t.Errorf("aids after detach and re-bind = %v", keys)
	}
}

func TestUpdateKeyRejectsInvalidPatches(t *testing.T) {
	env := startEnv(t)

	var (
		secret string
		kid    uint32
	)
	call(t, env, "io.kleinia.Keys1.IssueKey", "app1", `{"models":"m1","rpm":10}`).Store(&secret, &kid)
	call(t, env, "io.kleinia.Keys1.IssueKey", "app2", `{"aid":"agent-2"}`).Store(&secret, &kid)

	for _, tc := range []struct{ name, patch, wantErr string }{
		{"empty models entry", `{"models":"m1,,"}`, "models has an empty entry"},
		{"duplicate model", `{"models":"m1,m2,m1"}`, `models lists "m1" twice`},
		{"negative tpm", `{"tpm":-1}`, "tpm must not be negative (got -1)"},
		{"negative daily tokens", `{"daily_tokens":-100}`,
			"daily_tokens must not be negative (got -100)"},
		{"rpm as text", `{"rpm":"1"}`, "rpm must be a whole number (got string)"},
		{"aid held by another key", `{"aid":"agent-2"}`,
			`aid "agent-2" is already bound to key "app2"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectDBusError(t, env, "io.kleinia.Keys1.UpdateKey",
				[]any{"app1", tc.patch}, errInvalidArgs, tc.wantErr)
		})
	}
	// None of the rejected patches was applied.
	if k := listJSON(t, env, "io.kleinia.Keys1.ListKeys")[0]; k["models"] != "m1" ||
		k["rpm"] != float64(10) || k["tpm"] != nil || k["aid"] != "" {
		t.Errorf("a rejected patch changed the key: %v", k)
	}

	// A valid patch normalises what it sets, and 0 still clears a limit.
	call(t, env, "io.kleinia.Keys1.UpdateKey", "app1", `{"models":" m1 , m2 ","rpm":0,"aid":" agent-1 "}`)
	k := listJSON(t, env, "io.kleinia.Keys1.ListKeys")[0]
	if k["models"] != "m1,m2" || k["rpm"] != nil || k["aid"] != "agent-1" {
		t.Errorf("key after a valid patch = %v", k)
	}

	// An unknown key is an error, even for a patch with nothing to change.
	expectDBusError(t, env, "io.kleinia.Keys1.UpdateKey", []any{"nope", `{}`},
		"org.freedesktop.DBus.Error.Failed", `update key "nope"`)
}

// ---------------------------------------------------------------------------
// Health, gating, transport and introspection contracts
// ---------------------------------------------------------------------------

func TestSourceHealthReportsCooldown(t *testing.T) {
	env := startEnv(t)

	var id uint32
	call(t, env, "io.kleinia.Sources1.AddSource", marshalPayload(t, validSourcePayload())).Store(&id)
	health := func() map[string]any {
		t.Helper()
		return listedSource(t, env, id)["health"].(map[string]any)
	}

	// Healthy: no failures and no cooldown.
	if h := health(); h["state"] != "ok" || h["fails"] != float64(0) || h["cooling_until"] != "" {
		t.Errorf("healthy source reports %v", h)
	}

	// Failures below the cooldown threshold are counted and nothing else.
	env.rt.ReportFailure(int64(id))
	env.rt.ReportFailure(int64(id))
	if h := health(); h["state"] != "ok" || h["fails"] != float64(2) || h["cooling_until"] != "" {
		t.Errorf("source with two failures reports %v", h)
	}

	// The third failure starts the router's cooldown; its expiry is handed
	// out as RFC3339.
	env.rt.ReportFailure(int64(id))
	h := health()
	if h["state"] != "cooling" || h["fails"] != float64(3) {
		t.Fatalf("cooling source reports %v", h)
	}
	until, err := time.Parse(time.RFC3339, h["cooling_until"].(string))
	if err != nil {
		t.Fatalf("cooling_until = %v, want RFC3339: %v", h["cooling_until"], err)
	}
	// The router cools a source down for 60 seconds; formatting drops the
	// fraction of a second.
	if left := time.Until(until); left < 58*time.Second || left > 61*time.Second {
		t.Errorf("cooling_until is %v away, want about 60s", left)
	}

	// A disabled source is reported as such, without cooldown or failures.
	call(t, env, "io.kleinia.Sources1.UpdateSource", id, `{"enabled":false}`)
	if h := health(); h["state"] != "disabled" || h["cooling_until"] != "" || h["fails"] != float64(0) {
		t.Errorf("disabled source reports %v", h)
	}
}

func TestPolkitActions(t *testing.T) {
	// The polkit action a system-bus caller needs for every method of the
	// management interfaces. "" marks a method that neither changes state
	// nor spends upstream quota. TestSource sends a real request with the
	// stored upstream key and therefore needs ActionManage.
	want := map[string]string{
		"io.kleinia.Sources1.ListSources":  "",
		"io.kleinia.Sources1.AddSource":    ActionManage,
		"io.kleinia.Sources1.UpdateSource": ActionManage,
		"io.kleinia.Sources1.RemoveSource": ActionManage,
		"io.kleinia.Sources1.SetPriority":  ActionManage,
		"io.kleinia.Sources1.SetWeight":    ActionManage,
		"io.kleinia.Sources1.TestSource":   ActionManage,

		"io.kleinia.Keys1.ListKeys":   "",
		"io.kleinia.Keys1.IssueKey":   ActionGrant,
		"io.kleinia.Keys1.UpdateKey":  ActionManage,
		"io.kleinia.Keys1.SuspendKey": ActionManage,
		"io.kleinia.Keys1.ResumeKey":  ActionManage,
		"io.kleinia.Keys1.RevokeKey":  ActionManage,

		"io.kleinia.Models1.ListPrices":  "",
		"io.kleinia.Models1.SetPrice":    ActionManage,
		"io.kleinia.Models1.RemovePrice": ActionManage,

		"io.kleinia.Usage1.Summary":    "",
		"io.kleinia.Usage1.Histogram":  "",
		"io.kleinia.Usage1.Stats":      "",
		"io.kleinia.Usage1.Recent":     "",
		"io.kleinia.Usage1.Logs":       "",
		"io.kleinia.Usage1.KeyWindows": "",
	}
	got := map[string]string{}
	for iface, ie := range newDispatchTree()[Path] {
		if !strings.HasPrefix(iface, "io.kleinia.") {
			continue
		}
		for member, e := range ie.methods {
			got[iface+"."+member] = e.action
		}
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("polkit actions differ from the declared surface:\n want %v\n got %v", want, got)
	}
}

// callMessage builds the method-call message invoke dispatches, as it
// arrives from a bus client that owns the unique name :1.0.
func callMessage(member string, body ...any) *dbus.Message {
	return &dbus.Message{
		Type: dbus.TypeMethodCall,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldPath:      dbus.MakeVariant(Path),
			dbus.FieldInterface: dbus.MakeVariant(ifaceSources),
			dbus.FieldMember:    dbus.MakeVariant(member),
			dbus.FieldSender:    dbus.MakeVariant(":1.0"),
		},
		Body: body,
	}
}

func TestP2PSocketIsOwnerOnly(t *testing.T) {
	// Pin the umask so the test does not depend on the environment's.
	prev := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(prev) })

	env := startEnv(t)

	fi, err := os.Stat(env.sock)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("socket mode = %o, want 600", got)
	}
	// The mask narrowed for the bind is restored once the listener is up.
	if got := syscall.Umask(0o022); got != 0o022 {
		t.Errorf("process umask after the p2p start = %o, want 022", got)
	}
	// startEnv's client connected through the owner-only socket.
	if env.cli == nil {
		t.Fatal("client did not connect")
	}
}

func TestIntrospectionMatchesDispatch(t *testing.T) {
	type xmlArg struct {
		Type      string `xml:"type,attr"`
		Direction string `xml:"direction,attr"`
	}
	var node struct {
		Interface []struct {
			Name   string `xml:"name,attr"`
			Method []struct {
				Name string   `xml:"name,attr"`
				Arg  []xmlArg `xml:"arg"`
			} `xml:"method"`
		} `xml:"interface"`
	}
	for path, ifaces := range newDispatchTree() {
		for name, ie := range ifaces {
			node.Interface = nil
			if err := xml.Unmarshal([]byte("<node>"+ie.xml+"</node>"), &node); err != nil {
				t.Fatalf("%s %s: introspection XML: %v", path, name, err)
			}
			var found bool
			for _, xi := range node.Interface {
				if xi.Name != name {
					continue
				}
				found = true
				documented := map[string]int{}
				for _, m := range xi.Method {
					nArgs := 0
					for _, a := range m.Arg {
						if a.Direction == "in" {
							nArgs++
						}
					}
					documented[m.Name] = nArgs
				}
				if !reflect.DeepEqual(documented, methodArities(ie)) {
					t.Errorf("%s %s: introspection documents %v, dispatch expects %v",
						path, name, documented, methodArities(ie))
				}
			}
			if !found {
				t.Errorf("%s: dispatch has interface %s, its XML does not", path, name)
			}
		}
	}
}

// methodArities lists a dispatched interface's methods with the number of
// arguments each expects.
func methodArities(ie *ifaceEntry) map[string]int {
	out := make(map[string]int, len(ie.methods))
	for member, e := range ie.methods {
		out[member] = e.nArgs
	}
	return out
}

// ---------------------------------------------------------------------------
// Usage rows
// ---------------------------------------------------------------------------

func TestUsageRowsCarryEstimated(t *testing.T) {
	// usageToJSON decides the wire shape; it passes the flag through for
	// both values.
	for _, estimated := range []bool{false, true} {
		b, err := json.Marshal(usageToJSON(store.UsageRow{Estimated: estimated}))
		if err != nil {
			t.Fatalf("marshal usage row: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("usage row json %s: %v", b, err)
		}
		if got, ok := m["estimated"].(bool); !ok || got != estimated {
			t.Errorf("estimated = %v, want %v (row %s)", m["estimated"], estimated, b)
		}
	}

	// Both methods that hand out rows render exactly what the store returns.
	// Logs replies with the rows and the total, so it is read directly.
	env := startEnv(t)
	row := store.UsageRow{TS: time.Now().UTC().Format(time.RFC3339Nano), KeyName: "app1",
		ModelAlias: "model-a", In: 10, Out: 5, Status: 200, Estimated: true}
	if err := env.st.InsertUsage(row); err != nil {
		t.Fatalf("InsertUsage: %v", err)
	}
	stored, err := env.st.RecentUsage(1)
	if err != nil || len(stored) != 1 {
		t.Fatalf("RecentUsage: rows %d, err %v", len(stored), err)
	}
	var (
		logged []string
		total  uint32
	)
	call(t, env, "io.kleinia.Usage1.Logs", "2000-01-01T00:00:00Z", uint32(0), uint32(10), "").
		Store(&logged, &total)
	for method, rows := range map[string][]map[string]any{
		"Recent": listJSON(t, env, "io.kleinia.Usage1.Recent", uint32(10)),
		"Logs":   decodeJSONList(t, "Logs", logged),
	} {
		if len(rows) != 1 {
			t.Fatalf("%s: got %d rows, want 1", method, len(rows))
		}
		if got, ok := rows[0]["estimated"].(bool); !ok || got != stored[0].Estimated {
			t.Errorf("%s: estimated = %v, want %v as stored", method, rows[0]["estimated"], stored[0].Estimated)
		}
	}
}

func TestKeyWindowsLimitsFollowTheBinding(t *testing.T) {
	env := startEnv(t)

	var (
		secret string
		kid    uint32
		raw    string
	)
	call(t, env, "io.kleinia.Keys1.IssueKey", "app1", `{"rpm":10}`).Store(&secret, &kid)
	call(t, env, "io.kleinia.Usage1.KeyWindows", "aid:agent-1").Store(&raw)
	if want := `"limits":{"rpm":null,"tpm":null,"daily_tokens":null}`; !strings.Contains(raw, want) {
		t.Errorf("unbound aid reports %s, want %s", raw, want)
	}

	// A revoked key keeps its identity bound, so the identity still shows
	// the key's limits.
	call(t, env, "io.kleinia.Keys1.UpdateKey", "app1", `{"aid":"agent-1"}`)
	call(t, env, "io.kleinia.Keys1.RevokeKey", "app1")
	call(t, env, "io.kleinia.Usage1.KeyWindows", "aid:agent-1").Store(&raw)
	if want := `"limits":{"rpm":10,"tpm":null,"daily_tokens":null}`; !strings.Contains(raw, want) {
		t.Errorf("aid of a revoked key reports %s, want %s", raw, want)
	}

	expectDBusError(t, env, "io.kleinia.Usage1.KeyWindows", []any{"key:nope"},
		errInvalidArgs, `KeyWindows: no key "nope"`)
}
