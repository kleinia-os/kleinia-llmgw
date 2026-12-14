// llmgwctl manages the Kleinia model gateway: sources, keys and usage.
// It writes the same SQLite file the daemon serves (WAL allows concurrent
// access); the daemon notices external commits through its data-version
// probe and republishes the sources to its router, key changes are read
// per request. Commands validate what they are about to write: a rejected
// invocation leaves the database unchanged.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"kleinia.io/llmgw/internal/store"
)

// defaultDBPath is where the packaged daemon keeps its state. A relative
// default would scatter an empty database over whatever directory the CLI
// happens to run in.
const defaultDBPath = "/var/lib/kleinia/llmgw/state.db"

func main() {
	fs := flag.NewFlagSet("llmgwctl", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	db := fs.String("db", defaultDBPath, "SQLite state database path")
	fs.Usage = printUsage
	switch err := fs.Parse(os.Args[1:]); {
	case err == nil:
	case errors.Is(err, flag.ErrHelp):
		os.Exit(0) // -h/--help: the usage was printed
	default:
		os.Exit(2) // unknown flag: the error and the usage were printed
	}
	if *db == "" {
		must(errors.New("-db must not be empty"))
	}
	if fs.NArg() < 1 {
		usage()
	}
	cmd, args := fs.Arg(0), fs.Args()[1:]
	var st *store.Store
	// open brings the state database up on first use. Help and unknown
	// commands return before it is ever touched: -h must work without the
	// daemon's database (and without creating one).
	open := func() *store.Store {
		if st == nil {
			must(becomeDBOwner(*db))
			s, err := store.Open(*db)
			must(err)
			st = s
		}
		return st
	}
	switch cmd {
	case "source":
		must(sourceCmd(open, args))
	case "key":
		must(keyCmd(open, args))
	case "usage":
		must(usageCmd(open, args))
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
	}
	if st != nil {
		st.Close()
	}
}

// printUsage writes the whole command surface. It is what the top-level
// -h/--help shows and what the flag package prints on a bad flag.
func printUsage() {
	fmt.Fprint(os.Stderr, usageText)
}

// usage is printUsage for an invocation that does not name a usable
// command: the usage text and exit status 2.
func usage() {
	printUsage()
	os.Exit(2)
}

const usageText = `llmgwctl — manage the Kleinia model gateway

Usage:
  llmgwctl [-db PATH] COMMAND ...

  llmgwctl source add NAME --type openai|openai-responses|anthropic --base URL
              [--key K | --key-file F] [--priority N] [--weight N]
              [--model alias=upstream]...          # bare --model x maps x→x
  llmgwctl source list
  llmgwctl source remove NAME
  llmgwctl key add NAME [--models a,b|'*'] [--rpm N] [--tpm N] [--daily-tokens N]
  llmgwctl key list
  llmgwctl key suspend NAME           # temporary hold (agentctl freeze)
  llmgwctl key resume NAME
  llmgwctl key revoke NAME
  llmgwctl key bind-aid NAME AID      # empty AID detaches
  llmgwctl usage [--since 24h]        # aggregates by key/model/source/agent
  llmgwctl usage recent [--limit N]   # last raw rows

Upstream source types:
  openai             OpenAI Chat Completions
  openai-responses   OpenAI Responses
  anthropic          Anthropic Messages

Run as root, llmgwctl edits the database as the user who owns it, so the
gateway's own files never change owner; a database that does not exist yet
is left to the gateway service to create.

Run "llmgwctl COMMAND -h" for a subcommand's flags.
`

// subUsage installs a -h handler on fs that prints the command's usage text.
func subUsage(fs *flag.FlagSet, text string) {
	fs.Usage = func() { fmt.Fprint(os.Stderr, text) }
}

// sourceCmd dispatches the "source" subcommands. open brings the state
// database up on first use, so a subcommand that rejects its arguments or
// shows its usage never touches it.
func sourceCmd(open func() *store.Store, args []string) error {
	if len(args) < 1 {
		return errors.New("source needs a subcommand (add, list, remove)")
	}
	switch args[0] {
	case "add":
		return sourceAddCmd(open, args[1:])

	case "list":
		if len(args) != 1 {
			return errors.New("usage: source list")
		}
		return sourceList(open())

	case "remove":
		if len(args) != 2 {
			return errors.New("usage: source remove NAME")
		}
		srcs, err := open().ListSources()
		if err != nil {
			return err
		}
		for _, s := range srcs {
			if s.Name == args[1] {
				return open().DeleteSource(s.ID)
			}
		}
		return fmt.Errorf("source %q not found", args[1])

	default:
		return fmt.Errorf("unknown source subcommand %q (want add, list or remove)", args[0])
	}
}

const sourceAddUsage = `usage: source add NAME --type openai|openai-responses|anthropic --base URL
                [--key K | --key-file F] [--priority N] [--weight N]
                [--model alias=upstream]...

  --type            upstream protocol (required)
  --base            upstream base URL, absolute http(s), no userinfo (required)
  --key             upstream API key; optional for keyless local upstreams
  --key-file        file containing the API key (prefer this over --key)
  --priority        priority tier, higher wins, 0 or greater
  --weight          share within the tier, 0 or greater
  --model           alias=upstream mapping, repeatable; a bare name maps to
                    itself; at least one is required
`

// sourceAddCmd creates one upstream source. Every field is validated before
// the store is touched, so a rejected invocation writes nothing.
func sourceAddCmd(open func() *store.Store, args []string) error {
	fs := flag.NewFlagSet("source add", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	subUsage(fs, sourceAddUsage)
	typ := fs.String("type", "", "upstream protocol: openai, openai-responses or anthropic (required)")
	base := fs.String("base", "", "upstream base URL (required)")
	key := fs.String("key", "", "upstream API key (optional; prefer --key-file)")
	keyFile := fs.String("key-file", "", "file containing the upstream API key")
	priority := fs.Int64("priority", 0, "priority tier, higher wins (0 or greater)")
	weight := fs.Int64("weight", 0, "weight within the tier (0 or greater)")
	var models multiFlag
	fs.Var(&models, "model", "model mapping alias=upstream (repeatable; a bare name maps to itself)")
	// The name may stand before the flags ("source add NAME --type ...") or
	// after them; the flag package parses only leading flags, so a leading
	// NAME is pulled out first.
	var name string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	switch {
	case name == "" && fs.NArg() == 0:
		return errors.New(sourceAddUsage + "\n" + "source add needs a NAME")
	case name == "":
		name = fs.Arg(0)
		if fs.NArg() > 1 {
			return fmt.Errorf("unexpected argument %q\n\n%s", fs.Arg(1), sourceAddUsage)
		}
	case fs.NArg() != 0:
		return fmt.Errorf("unexpected argument %q\n\n%s", fs.Arg(0), sourceAddUsage)
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("source NAME must not be empty")
	}
	if *typ == "" {
		return fmt.Errorf("--type is required; one of %s", sourceTypeList())
	}
	if *base == "" {
		return errors.New("--base is required")
	}
	if err := checkSourceType(*typ); err != nil {
		return err
	}
	baseURL, err := checkBaseURL(*base)
	if err != nil {
		return err
	}
	if err := checkNonNegative("priority", *priority); err != nil {
		return err
	}
	if err := checkNonNegative("weight", *weight); err != nil {
		return err
	}
	maps, err := parseModelFlags(models)
	if err != nil {
		return err
	}
	apiKey, err := readAPIKey(*key, *keyFile)
	if err != nil {
		return err
	}
	id, err := open().AddSource(store.Source{
		Name: name, Type: *typ, BaseURL: baseURL, APIKey: apiKey,
		Priority: int(*priority), Weight: int(*weight), Enabled: true,
	}, maps)
	if err != nil {
		return err
	}
	fmt.Printf("source %q added (id %d, %d models)\n", name, id, len(maps))
	return nil
}

// readAPIKey resolves the upstream credential: the value of --key, or the
// trimmed content of --key-file. Both empty is valid — keyless local
// upstreams such as Ollama need no key.
func readAPIKey(key, keyFile string) (string, error) {
	if key != "" {
		if keyFile != "" {
			return "", errors.New("give the API key with --key or --key-file, not both")
		}
		return key, nil
	}
	if keyFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(keyFile)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func sourceList(st *store.Store) error {
	srcs, err := st.ListSources()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tTYPE\tPRIORITY\tWEIGHT\tENABLED\tMODELS\tBASE")
	for _, s := range srcs {
		maps, _ := st.SourceModels(s.ID)
		aliases := make([]string, len(maps))
		for i, m := range maps {
			aliases[i] = m.Alias
			if m.UpstreamModel != m.Alias {
				aliases[i] = m.Alias + "=" + m.UpstreamModel
			}
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%d\t%d\t%v\t%s\t%s\n",
			s.ID, s.Name, s.Type, s.Priority, s.Weight, s.Enabled, strings.Join(aliases, ","), s.BaseURL)
	}
	return w.Flush()
}

const keyAddUsage = `usage: key add NAME [--models a,b|'*'] [--rpm N] [--tpm N] [--daily-tokens N]

  --models         alias allow-list, "*" (default) serves every model
  --rpm            requests per rolling minute, 0 = unlimited
  --tpm            tokens per rolling minute, 0 = unlimited
  --daily-tokens   input+output tokens per calendar day, 0 = unlimited
`

func keyCmd(open func() *store.Store, args []string) error {
	if len(args) < 1 {
		return errors.New("key needs a subcommand (add, list, suspend, resume, revoke, bind-aid)")
	}
	switch args[0] {
	case "add":
		return keyAddCmd(open, args[1:])

	case "list":
		if len(args) != 1 {
			return errors.New("usage: key list")
		}
		keys, err := open().ListKeys()
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tENABLED\tSUSP\tMODELS\tRPM\tTPM\tDAILY\tAID\tCREATED")
		for _, k := range keys {
			fmt.Fprintf(w, "%d\t%s\t%v\t%v\t%s\t%s\t%s\t%s\t%s\t%s\n", k.ID, k.Name, k.Enabled, k.Suspended, k.Models,
				optShow(k.RPM), optShow(k.TPM), optShow(k.DailyTokens), k.AID, k.CreatedAt)
		}
		return w.Flush()

	case "suspend":
		if len(args) != 2 {
			return errors.New("usage: key suspend NAME  (temporary hold, e.g. agentctl freeze)")
		}
		return open().SetKeySuspended(args[1], true)

	case "resume":
		if len(args) != 2 {
			return errors.New("usage: key resume NAME")
		}
		return open().SetKeySuspended(args[1], false)

	case "revoke":
		if len(args) != 2 {
			return errors.New("usage: key revoke NAME")
		}
		return open().RevokeKey(args[1])

	case "bind-aid":
		if len(args) != 3 {
			return errors.New("usage: key bind-aid NAME AID  (empty AID detaches)")
		}
		return open().BindKeyAID(args[1], args[2])

	default:
		return fmt.Errorf("unknown key subcommand %q (want add, list, suspend, resume, revoke or bind-aid)", args[0])
	}
}

// keyAddCmd creates a gateway key and prints its secret once. Limits are
// validated before the key is written: a negative one would block the key
// forever, because no window can satisfy it.
func keyAddCmd(open func() *store.Store, args []string) error {
	fs := flag.NewFlagSet("key add", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	subUsage(fs, keyAddUsage)
	models := fs.String("models", "*", "comma-separated alias whitelist or *")
	rpm := fs.Int64("rpm", 0, "requests per minute limit (0=none)")
	tpm := fs.Int64("tpm", 0, "tokens per minute limit (0=none)")
	daily := fs.Int64("daily-tokens", 0, "daily in+out token limit (0=none)")
	// The name may stand before the flags ("key add NAME --rpm ...") or
	// after them; the flag package parses only leading flags, so a leading
	// NAME is pulled out first.
	var name string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	switch {
	case name == "" && fs.NArg() == 0:
		return errors.New(keyAddUsage + "\n" + "key add needs a NAME")
	case name == "":
		name = fs.Arg(0)
		if fs.NArg() > 1 {
			return fmt.Errorf("unexpected argument %q\n\n%s", fs.Arg(1), keyAddUsage)
		}
	case fs.NArg() != 0:
		return fmt.Errorf("unexpected argument %q\n\n%s", fs.Arg(0), keyAddUsage)
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("key NAME must not be empty")
	}
	allow, err := checkModelList(*models)
	if err != nil {
		return err
	}
	for _, lim := range []struct {
		name string
		v    int64
	}{{"rpm", *rpm}, {"tpm", *tpm}, {"daily-tokens", *daily}} {
		if err := checkNonNegative(lim.name, lim.v); err != nil {
			return err
		}
	}
	k, err := open().AddKey(name, allow, optInt(rpm), optInt(tpm), optInt(daily))
	if err != nil {
		return err
	}
	fmt.Printf("key created for %q:\n  %s\n", k.Name, k.Key)
	return nil
}

func usageCmd(open func() *store.Store, args []string) error {
	if len(args) > 0 && args[0] == "recent" {
		return usageRecentCmd(open, args[1:])
	}

	fs := flag.NewFlagSet("usage", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	subUsage(fs, "usage: usage [--since 24h]   # aggregates by key/model/source/agent; --since is a duration\n")
	since := fs.Duration("since", 24*time.Hour, "aggregate window, e.g. 24h, 30m (must be positive)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q\n\nusage: usage [--since 24h]", fs.Arg(0))
	}
	if *since <= 0 {
		return fmt.Errorf("--since must be greater than zero (got %s)", *since)
	}
	byKey, byModel, bySource, byAid, err := open().SummarySince(
		time.Now().UTC().Add(-*since).Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	dump := func(title string, rows []store.Agg) {
		fmt.Printf("\n%s\n", title)
		w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "  LABEL\tREQUESTS\tIN\tOUT\tCOST$")
		for _, a := range rows {
			cost := "-"
			if a.CostEst != nil {
				cost = fmt.Sprintf("%.4f", *a.CostEst)
			}
			fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%s\n", a.Label, a.Requests, a.InTokens, a.OutTokens, cost)
		}
		w.Flush()
	}
	dump("by key:", byKey)
	dump("by model:", byModel)
	dump("by source:", bySource)
	dump("by agent (aid):", byAid)
	return nil
}

func usageRecentCmd(open func() *store.Store, args []string) error {
	fs := flag.NewFlagSet("usage recent", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	subUsage(fs, "usage: usage recent [--limit N]   # last raw rows; --limit is a positive whole number\n")
	limit := fs.Int("limit", 20, "number of rows to show")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q\n\nusage: usage recent [--limit N]", fs.Arg(0))
	}
	if *limit <= 0 {
		return fmt.Errorf("--limit must be a positive whole number (got %d)", *limit)
	}
	rows, err := open().RecentUsage(*limit)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "TS\tREQ\tIDENT\tAID\tSOURCE\tFORMAT\tALIAS\tIN\tOUT\tCOST\tMS\tSTATUS")
	for _, r := range rows {
		cost := "-"
		if r.Cost != nil {
			cost = fmt.Sprintf("%.6f", *r.Cost)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%d\t%d\n",
			r.TS, shortReq(r.ReqID), r.KeyName, r.AID, r.SourceName, r.ClientFormat, r.ModelAlias,
			r.In, r.Out, cost, r.LatencyMS, r.Status)
	}
	return w.Flush()
}

// shortReq keeps the recent-usage table narrow (req_0123456789abcdef → 0123…).
func shortReq(r string) string {
	if len(r) > 13 {
		return r[4:13] + "…"
	}
	return r
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func optInt(v *int64) *int64 {
	if v == nil || *v == 0 {
		return nil
	}
	return v
}

func optShow(v *int64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *v)
}

// errSilent is returned after a FlagSet already printed the reason on
// stderr, so must does not print it a second time. errHelp is returned
// after a subcommand's -h printed its usage; the process exits 0.
var (
	errSilent = errors.New("quiet failure")
	errHelp   = errors.New("help shown")
)

// parseFlags parses a subcommand's arguments. A parse error has already
// been reported by the FlagSet (quiet exit 1); -h has already printed the
// subcommand's usage (quiet exit 0).
func parseFlags(fs *flag.FlagSet, args []string) error {
	err := fs.Parse(args)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, flag.ErrHelp):
		return errHelp
	default:
		return errSilent
	}
}

// becomeDBOwner makes a root invocation edit the database as the user who
// owns it. The packaged daemon runs as its own system user: a root run that
// opened the database as root could leave root-owned journal files behind,
// which the daemon then cannot write. A database that does not exist yet is
// never created by root — the gateway creates it on its first start, and a
// root-owned file would keep that start from succeeding. Invocations by any
// other user are left alone.
func becomeDBOwner(path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s does not exist: start the gateway service first, it creates the state database as its own user", path)
	}
	if err != nil {
		return err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid == 0 {
		return nil
	}
	// Groups go first: they can only be dropped while still root.
	if err := syscall.Setgroups(nil); err != nil {
		return fmt.Errorf("drop supplementary groups: %w", err)
	}
	if err := syscall.Setgid(int(owner.Gid)); err != nil {
		return fmt.Errorf("switch to group %d: %w", owner.Gid, err)
	}
	if err := syscall.Setuid(int(owner.Uid)); err != nil {
		return fmt.Errorf("switch to user %d: %w", owner.Uid, err)
	}
	return nil
}

func must(err error) {
	switch {
	case err == nil:
		return
	case errors.Is(err, errHelp):
		os.Exit(0)
	case errors.Is(err, errSilent):
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
