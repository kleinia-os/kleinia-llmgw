package pricer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"kleinia.io/llmgw/internal/ir"
)

func fp(v float64) *float64 { return &v }

func load(t *testing.T, path string) *Pricer {
	t.Helper()
	p, err := LoadPrices(path)
	if err != nil {
		t.Fatalf("LoadPrices(%q): %v", path, err)
	}
	return p
}

func almostEq(got, want float64) bool { return got > want-1e-9 && got < want+1e-9 }

// TestCostFourComponents checks the four-component pricing formula (IR
// semantics: a cache read is carved out of the input; a cache write is a
// dimension of its own):
//
//	in=0.14 out=0.42 cr=0.014 cw=0.175 (USD / 1M tokens)
//	Usage{in=1_200_000, out=800_000, cr=200_000, cw=100_000}
//	→ (1_200_000−200_000)×0.14 + 200_000×0.014 + 800_000×0.42
//	  + 100_000×0.175 = 0.14 + 0.0028 + 0.336 + 0.0175 = 0.4963
func TestCostFourComponents(t *testing.T) {
	p := load(t, "")
	if err := p.Set("m", ModelPrice{
		InputPerMTok: fp(0.14), OutputPerMTok: fp(0.42),
		CacheReadPerMTok: fp(0.014), CacheWritePerMTok: fp(0.175),
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	c := p.Cost("m", ir.Usage{
		InputTokens: 1_200_000, OutputTokens: 800_000,
		CacheReadTokens: 200_000, CacheWriteTokens: 100_000,
	})
	if c == nil || !almostEq(*c, 0.4963) {
		t.Fatalf("four-component cost = %v, want 0.4963", c)
	}
}

// TestCostDisabledComponents covers what a component without a price means.
func TestCostDisabledComponents(t *testing.T) {
	p := load(t, "")
	// Only in and out priced: cache reads are billed as input (the
	// conservative choice) and cache writes cost nothing
	if err := p.Set("plain", ModelPrice{
		InputPerMTok: fp(0.1), OutputPerMTok: fp(0.4),
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	c := p.Cost("plain", ir.Usage{
		InputTokens: 1_000_000, OutputTokens: 500_000,
		CacheReadTokens: 400_000, CacheWriteTokens: 300_000,
	})
	// 1M all at the 0.1 input price (including the 400k cache reads)
	// + 0.5M x 0.4; cache writes 0
	if c == nil || !almostEq(*c, 0.1+0.2) {
		t.Fatalf("in/out-only cost = %v, want 0.3", c)
	}
	// Only cache reads priced (so they are carved out): without an input
	// price the input itself costs nothing
	if err := p.Set("cr-only", ModelPrice{
		CacheReadPerMTok: fp(0.01),
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	c = p.Cost("cr-only", ir.Usage{
		InputTokens: 1_000_000, CacheReadTokens: 300_000, OutputTokens: 9,
	})
	if c == nil || !almostEq(*c, 0.003) {
		t.Fatalf("cache-read-only cost = %v, want 0.003", c)
	}
	// A zero price is a valid setting
	if err := p.Set("free", ModelPrice{InputPerMTok: fp(0)}); err != nil {
		t.Fatalf("free pricing rejected: %v", err)
	}
	if c := p.Cost("free", ir.Usage{InputTokens: 5_000_000}); c == nil || *c != 0 {
		t.Fatalf("free cost = %v, want 0", c)
	}
	// Unpriced: nil (a price is never guessed)
	if got := p.Cost("unknown", ir.Usage{}); got != nil {
		t.Fatalf("unpriced cost = %v, want nil", *got)
	}
}

func TestPricerValidation(t *testing.T) {
	p := load(t, "")
	if err := p.Set("", ModelPrice{InputPerMTok: fp(1)}); err == nil {
		t.Fatal("empty alias accepted")
	}
	if err := p.Set("m", ModelPrice{InputPerMTok: fp(-1)}); err == nil {
		t.Fatal("negative input accepted")
	}
	if err := p.Set("m", ModelPrice{CacheWritePerMTok: fp(-0.1)}); err == nil {
		t.Fatal("negative cache write accepted")
	}
	if err := p.Set("m", ModelPrice{}); err == nil {
		t.Fatal("no-component price accepted")
	}
}

func TestPricerSetRemovePersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prices.json")
	p := load(t, path)

	if got := p.Cost("m1", ir.Usage{InputTokens: 1000}); got != nil {
		t.Fatalf("cost before pricing = %v, want nil", *got)
	}
	// Live: takes effect for the requests that follow, without a restart
	if err := p.Set("m1", ModelPrice{
		InputPerMTok: fp(0.5), OutputPerMTok: fp(1.5),
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	c := p.Cost("m1", ir.Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000})
	if c == nil || !almostEq(*c, 2.0) {
		t.Fatalf("cost after Set = %v, want 2.0", c)
	}
	// Persisted and kept across a reload (a two-key JSON: no cache
	// components)
	p2 := load(t, path)
	c2 := p2.Cost("m1", ir.Usage{InputTokens: 1_000_000})
	if c2 == nil || !almostEq(*c2, 0.5) {
		t.Fatalf("cost after reload = %v, want 0.5", c2)
	}
	// File shape: {"models": {alias: {the enabled components...}}}; a
	// component without a price is absent
	raw, _ := os.ReadFile(path)
	var shape map[string]any
	if err := json.Unmarshal(raw, &shape); err != nil {
		t.Fatalf("persisted shape: %v (%s)", err, raw)
	}
	m1 := shape["models"].(map[string]any)["m1"].(map[string]any)
	if m1["input_per_mtok"] != float64(0.5) {
		t.Fatalf("persisted input price wrong: %s", raw)
	}
	for _, absent := range []string{"cache_read_per_mtok", "cache_write_per_mtok"} {
		if _, ok := m1[absent]; ok {
			t.Fatalf("disabled component %q persisted: %s", absent, raw)
		}
	}
	// Further components round-trip through the file
	if err := p2.Set("m2", ModelPrice{
		InputPerMTok: fp(1), CacheWritePerMTok: fp(2),
	}); err != nil {
		t.Fatalf("Set m2: %v", err)
	}
	p3 := load(t, path)
	c3 := p3.Cost("m2", ir.Usage{
		InputTokens: 2_000_000, CacheWriteTokens: 1_000_000,
	})
	if c3 == nil || !almostEq(*c3, 2.0+2.0) {
		t.Fatalf("m2 cost after reload = %v, want 4.0", c3)
	}
	// Remove: the cost is unknown again and the entry leaves the file
	if err := p3.Remove("m1"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := p3.Cost("m1", ir.Usage{}); got != nil {
		t.Fatalf("cost after Remove = %v, want nil", *got)
	}
	raw, _ = os.ReadFile(path)
	if string(raw) != "" && jsonToMap(t, raw)["models"].(map[string]any)["m1"] != nil {
		t.Fatalf("m1 still in file after Remove: %s", raw)
	}
}

func jsonToMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("bad json %s: %v", raw, err)
	}
	return m
}

func TestPricerListSorted(t *testing.T) {
	p := load(t, "")
	_ = p.Set("b", ModelPrice{InputPerMTok: fp(1)})
	_ = p.Set("a", ModelPrice{OutputPerMTok: fp(1)})
	list := p.List()
	if len(list) != 2 || list[0].Alias != "a" || list[1].Alias != "b" {
		t.Fatalf("List = %v", list)
	}
}

func TestLoadPricesRejectsMalformedTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prices.json")
	if err := os.WriteFile(path, []byte(`{"models": {"m": "free"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPrices(path); err == nil {
		t.Fatal("malformed price table loaded without an error")
	}
	if err := os.WriteFile(path, []byte(`{"models": {"m": {}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// A priced entry with no enabled component is a table error, not an
	// unpriced model.
	if _, err := LoadPrices(path); err == nil {
		t.Fatal("entry without any enabled component loaded without an error")
	}
}

func TestMutationsPersistBeforeGoingLive(t *testing.T) {
	// The table lives in a directory that cannot hold the tmp file, so the
	// write fails: the in-memory table must stay unchanged.
	dir := t.TempDir()
	path := filepath.Join(dir, "missing", "prices.json")
	p := load(t, path)
	if err := p.Set("m", ModelPrice{InputPerMTok: fp(1)}); err == nil {
		t.Fatal("Set succeeded although the table could not be persisted")
	}
	if got := p.Cost("m", ir.Usage{InputTokens: 1_000_000}); got != nil {
		t.Fatalf("unpersisted price went live: %v", *got)
	}
	if err := os.Mkdir(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := p.Set("m", ModelPrice{InputPerMTok: fp(1)}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := p.Remove("m"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := p.Cost("m", ir.Usage{InputTokens: 1_000_000}); got != nil {
		t.Fatalf("removed price still applies: %v", *got)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "prices.json.tmp")); !os.IsNotExist(err) {
		t.Fatalf("tmp file left behind: %v", err)
	}
}
