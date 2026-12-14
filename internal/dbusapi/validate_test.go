package dbusapi

import (
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"kleinia.io/llmgw/internal/pricer"
	"kleinia.io/llmgw/internal/store"
)

func TestCheckBaseURL(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    string // stored spelling when accepted
		wantErr string // "" when accepted, otherwise the whole message
	}{
		{raw: "http://127.0.0.1:11434/v1", want: "http://127.0.0.1:11434/v1"},
		{raw: "https://api.openai.test/v1", want: "https://api.openai.test/v1"},
		{raw: "http://[::1]:8080/v1", want: "http://[::1]:8080/v1"},
		{raw: "http://upstream.test", want: "http://upstream.test"},
		{raw: "HTTPS://upstream.test/v1", want: "HTTPS://upstream.test/v1"},
		{raw: "  https://upstream.test/v1\n", want: "https://upstream.test/v1"},

		{raw: "", wantErr: "base_url must not be empty"},
		{raw: "   ", wantErr: "base_url must not be empty"},
		{raw: "upstream.test/v1", wantErr: `base_url must start with http:// or https:// (got "upstream.test/v1")`},
		{raw: "//upstream.test/v1", wantErr: `base_url must start with http:// or https:// (got "//upstream.test/v1")`},
		{raw: "127.0.0.1:9/v1", wantErr: `base_url must start with http:// or https:// (got "127.0.0.1:9/v1")`},
		{raw: "ftp://upstream.test/v1", wantErr: `base_url must start with http:// or https:// (got "ftp://upstream.test/v1")`},
		{raw: "file:///etc/passwd", wantErr: `base_url must start with http:// or https:// (got "file:///etc/passwd")`},
		{raw: "http://", wantErr: `base_url must include a host (got "http://")`},
		{raw: "http:///v1", wantErr: `base_url must include a host (got "http:///v1")`},
		{raw: "http://user@upstream.test/v1", wantErr: "base_url must not contain a username or password; pass the credential as api_key"},
		{raw: "https://user:secret@upstream.test/v1", wantErr: "base_url must not contain a username or password; pass the credential as api_key"},
		{raw: "http://upstream.test/v1%zz", wantErr: `base_url is not a valid URL (got "http://upstream.test/v1%zz")`},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := checkBaseURL(tc.raw)
			switch {
			case tc.wantErr != "":
				if err == nil || err.Error() != tc.wantErr {
					t.Errorf("checkBaseURL(%q) error = %v, want %q", tc.raw, err, tc.wantErr)
				}
			case err != nil:
				t.Errorf("checkBaseURL(%q): unexpected error %v", tc.raw, err)
			case got != tc.want:
				t.Errorf("checkBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestCheckSourceModels(t *testing.T) {
	m := func(alias, upstream string) store.ModelMapping {
		return store.ModelMapping{Alias: alias, UpstreamModel: upstream}
	}
	// Accepted: every alias and upstream model is trimmed.
	got, err := checkSourceModels([]store.ModelMapping{m(" a ", " m1 "), m("b", "m2")})
	if err != nil {
		t.Fatalf("valid models: %v", err)
	}
	want := []store.ModelMapping{m("a", "m1"), m("b", "m2")}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("checkSourceModels trimmed = %v, want %v", got, want)
	}

	for _, tc := range []struct {
		name    string
		models  []store.ModelMapping
		wantErr string
	}{
		{"nil list", nil, "at least one model is required"},
		{"empty list", []store.ModelMapping{}, "at least one model is required"},
		{"blank alias", []store.ModelMapping{m("", "m")}, "model 1: alias must not be empty"},
		{"blank alias later in the list", []store.ModelMapping{m("a", "m"), m("  ", "m")},
			"model 2: alias must not be empty"},
		{"blank upstream", []store.ModelMapping{m("a", "")}, `model "a": upstream model must not be empty`},
		{"duplicate alias", []store.ModelMapping{m("a", "m"), m("a", "n")}, `model alias "a" is listed twice`},
		{"duplicate after trimming", []store.ModelMapping{m("a", "m"), m(" a ", "n")}, `model alias "a" is listed twice`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := checkSourceModels(tc.models)
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("checkSourceModels error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateSource(t *testing.T) {
	valid := func() store.Source {
		return store.Source{Name: "primary", Type: "openai", BaseURL: "http://127.0.0.1:9/v1",
			APIKey: " sk-up ", Enabled: true}
	}
	oneModel := []store.ModelMapping{{Alias: "model-a", UpstreamModel: "model-a"}}

	// Every type is accepted and api_key is trimmed.
	for _, typ := range sourceTypes {
		src := valid()
		src.Type = typ
		got, models, err := validateSource(src, oneModel)
		if err != nil {
			t.Fatalf("type %s: %v", typ, err)
		}
		if got.Type != typ || got.APIKey != "sk-up" || len(models) != 1 {
			t.Errorf("type %s: source = %+v, models = %v", typ, got, models)
		}
	}

	for _, tc := range []struct {
		name    string
		change  func(src *store.Source, models []store.ModelMapping) []store.ModelMapping
		wantErr string
	}{
		{"blank name", func(src *store.Source, m []store.ModelMapping) []store.ModelMapping {
			src.Name = " \t"
			return m
		}, "name must not be empty"},
		{"unknown type", func(src *store.Source, m []store.ModelMapping) []store.ModelMapping {
			src.Type = "anthropic-messages"
			return m
		}, `type must be one of openai, openai-responses, anthropic (got "anthropic-messages")`},
		{"bad base_url", func(src *store.Source, m []store.ModelMapping) []store.ModelMapping {
			src.BaseURL = "localhost:11434"
			return m
		}, `base_url must start with http:// or https:// (got "localhost:11434")`},
		{"negative priority", func(src *store.Source, m []store.ModelMapping) []store.ModelMapping {
			src.Priority = -1
			return m
		}, "priority must not be negative (got -1)"},
		{"negative weight", func(src *store.Source, m []store.ModelMapping) []store.ModelMapping {
			src.Weight = -3
			return m
		}, "weight must not be negative (got -3)"},
		{"no models", func(src *store.Source, _ []store.ModelMapping) []store.ModelMapping {
			return nil
		}, "at least one model is required"},
		{"duplicate alias", func(src *store.Source, _ []store.ModelMapping) []store.ModelMapping {
			return []store.ModelMapping{{Alias: "a", UpstreamModel: "m"}, {Alias: "a", UpstreamModel: "n"}}
		}, `model alias "a" is listed twice`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, models := valid(), oneModel
			models = tc.change(&src, models)
			_, _, err := validateSource(src, models)
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("validateSource error = %v, want %q", err, tc.wantErr)
			}
		})
	}

	// Zero priority and weight are fine, and a keyless source is valid.
	src, _, err := validateSource(store.Source{Name: "local", Type: "openai",
		BaseURL: "http://127.0.0.1:11434", Enabled: false}, oneModel)
	if err != nil {
		t.Fatalf("keyless source: %v", err)
	}
	if src.Priority != 0 || src.Weight != 0 || src.APIKey != "" || src.Enabled {
		t.Errorf("keyless source = %+v", src)
	}
}

func TestCheckModelAllowList(t *testing.T) {
	for _, tc := range []struct {
		raw, want, wantErr string
	}{
		{raw: "", want: "*"},
		{raw: "   ", want: "*"},
		{raw: "*", want: "*"},
		{raw: " * ", want: "*"},
		{raw: "model-a", want: "model-a"},
		{raw: " model-a , model-b ", want: "model-a,model-b"},

		{raw: "a,,b", wantErr: `models has an empty entry (got "a,,b")`},
		{raw: "a,", wantErr: `models has an empty entry (got "a,")`},
		{raw: ",a", wantErr: `models has an empty entry (got ",a")`},
		{raw: ",", wantErr: `models has an empty entry (got ",")`},
		{raw: "a,b,a", wantErr: `models lists "a" twice`},
		{raw: "a, a", wantErr: `models lists "a" twice`},
		{raw: "*,a", wantErr: `models cannot combine "*" with named aliases (got "*,a")`},
		{raw: "a,*", wantErr: `models cannot combine "*" with named aliases (got "a,*")`},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := checkModelAllowList(tc.raw)
			switch {
			case tc.wantErr != "":
				if err == nil || err.Error() != tc.wantErr {
					t.Errorf("checkModelAllowList(%q) error = %v, want %q", tc.raw, err, tc.wantErr)
				}
			case err != nil:
				t.Errorf("checkModelAllowList(%q): unexpected error %v", tc.raw, err)
			case got != tc.want:
				t.Errorf("checkModelAllowList(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestValidateKeyLimits(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	str := func(s string) *string { return &s }

	// Nothing given stays nothing; 0 is kept as sent (the store decides what
	// it means per method) and aid and models are normalised.
	got, err := validateKeyLimits(keyLimitsReq{})
	if err != nil {
		t.Fatalf("empty limits: %v", err)
	}
	if got.Models != nil || got.RPM != nil || got.TPM != nil || got.DailyTokens != nil || got.AID != nil {
		t.Errorf("empty limits became %+v", got)
	}
	got, err = validateKeyLimits(keyLimitsReq{Models: str(" a , b "), RPM: i64(0), TPM: i64(5), AID: str(" agent-1 ")})
	if err != nil {
		t.Fatalf("valid limits: %v", err)
	}
	if *got.Models != "a,b" || *got.RPM != 0 || *got.TPM != 5 || got.DailyTokens != nil || *got.AID != "agent-1" {
		t.Errorf("normalised limits = models %q rpm %d tpm %d daily %v aid %q",
			*got.Models, *got.RPM, *got.TPM, got.DailyTokens, *got.AID)
	}

	for _, tc := range []struct {
		name    string
		req     keyLimitsReq
		wantErr string
	}{
		{"negative rpm", keyLimitsReq{RPM: i64(-1)}, "rpm must not be negative (got -1); 0 means unlimited"},
		{"negative tpm", keyLimitsReq{TPM: i64(-20)}, "tpm must not be negative (got -20); 0 means unlimited"},
		{"negative daily tokens", keyLimitsReq{DailyTokens: i64(-1)},
			"daily_tokens must not be negative (got -1); 0 means unlimited"},
		{"bad models", keyLimitsReq{Models: str("a,")}, `models has an empty entry (got "a,")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateKeyLimits(tc.req)
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("validateKeyLimits error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestLimitOrNil(t *testing.T) {
	if got := limitOrNil(nil); got != nil {
		t.Errorf("limitOrNil(nil) = %v, want nil", *got)
	}
	if got := limitOrNil(new(int64)); got != nil {
		t.Errorf("limitOrNil(0) = %d, want nil", *got)
	}
	five := int64(5)
	if got := limitOrNil(&five); got == nil || *got != 5 {
		t.Errorf("limitOrNil(5) = %v, want 5", got)
	}
}

func TestDecodePayload(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		wantErr string // "" when accepted, otherwise the whole message
	}{
		{name: "object", raw: `{"name":"a","priority":3,"weight":null,"enabled":false}`},
		{name: "empty object", raw: `{}`},
		{name: "not json", raw: `{not json`, wantErr: "AddSource: bad json: invalid character 'n' looking for beginning of object key string"},
		{name: "array instead of object", raw: `[1]`,
			wantErr: "AddSource: bad json: json: cannot unmarshal array into Go value of type dbusapi.addSourceReq"},
		{name: "string for a number", raw: `{"priority":"3"}`, wantErr: "priority must be a whole number (got string)"},
		{name: "fraction for a whole number", raw: `{"weight":1.5}`, wantErr: "weight must be a whole number (got number 1.5)"},
		{name: "bool for a number", raw: `{"priority":true}`, wantErr: "priority must be a whole number (got bool)"},
		{name: "string for a bool", raw: `{"enabled":"yes"}`, wantErr: "enabled must be true or false (got string)"},
		{name: "number for a string", raw: `{"name":5}`, wantErr: "name must be a string (got number)"},
		{name: "string for a list", raw: `{"models":"model-a"}`, wantErr: "models must be a list (got string)"},
		{name: "number in a list entry", raw: `{"models":[{"alias":5,"upstream":"m"}]}`,
			wantErr: "models.0.alias must be a string (got number)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req addSourceReq
			derr := decodePayload("AddSource", tc.raw, &req)
			switch {
			case tc.wantErr == "" && derr != nil:
				t.Errorf("decodePayload(%s): unexpected error %v", tc.raw, derr)
			case tc.wantErr != "" && (derr == nil || derr.Name != errInvalidArgs || fmtBody(derr) != tc.wantErr):
				t.Errorf("decodePayload(%s) = %v, want %s with %q", tc.raw, derr, errInvalidArgs, tc.wantErr)
			}
		})
	}

	// The first accepted payload decoded as expected.
	var req addSourceReq
	if derr := decodePayload("AddSource", `{"name":"a","priority":3,"weight":null,"enabled":false}`, &req); derr != nil {
		t.Fatalf("decodePayload: %v", derr)
	}
	if req.Name != "a" || req.Priority == nil || *req.Priority != 3 || req.Weight != nil ||
		req.Enabled == nil || *req.Enabled {
		t.Errorf("decoded payload = %+v", req)
	}

	// Field types are read off the destination, so the price table gets its
	// own names.
	var mp pricer.ModelPrice
	derr := decodePayload("SetPrice", `{"input_per_mtok":"1"}`, &mp)
	if derr == nil || derr.Name != errInvalidArgs || fmtBody(derr) != "input_per_mtok must be a number (got string)" {
		t.Errorf("decodePayload on a price = %v, want the input_per_mtok message", derr)
	}
}

func fmtBody(derr *dbus.Error) string {
	if derr == nil {
		return "<nil>"
	}
	return strings.TrimSpace(strings.TrimPrefix(derr.Error(), derr.Name+":"))
}

func TestCoolingUntilRFC3339(t *testing.T) {
	if got := coolingUntilRFC3339(time.Time{}); got != "" {
		t.Errorf("zero time renders %q, want \"\"", got)
	}
	if got := coolingUntilRFC3339(time.Date(2026, 11, 29, 10, 0, 0, 500e6, time.UTC)); got != "2026-11-29T10:00:00Z" {
		t.Errorf("UTC expiry renders %q", got)
	}
	// The wire carries UTC whatever zone the router's clock is in.
	east := time.FixedZone("EAST", 8*60*60)
	if got := coolingUntilRFC3339(time.Date(2026, 11, 29, 18, 0, 0, 0, east)); got != "2026-11-29T10:00:00Z" {
		t.Errorf("expiry in UTC+8 renders %q", got)
	}
}
