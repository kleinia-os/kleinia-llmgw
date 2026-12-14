package dbusapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/godbus/dbus/v5"

	"kleinia.io/llmgw/internal/store"
)

// sourceTypes lists the upstream protocols a source can speak, in the order
// they are named in error messages. The gateway resolves a source's type
// against this list when it builds the upstream codec, so a source stored
// with any other type can never serve a request; the type is therefore
// checked before anything is written.
var sourceTypes = []string{"openai", "openai-responses", "anthropic"}

// validateSource checks one complete source record — its fields and its
// model mappings — and returns it in the spelling that is stored:
// surrounding whitespace is removed from name, base_url, api_key and from
// every alias and upstream model. AddSource assembles the record from its
// payload, UpdateSource overlays its patch on the stored row and
// SetPriority/SetWeight change one number; all of them call this function,
// so a record is checked exactly as it is about to be saved and a field a
// patch leaves untouched must already be valid.
//
// Rules:
//   - name, type and base_url are required;
//   - type is one of sourceTypes;
//   - base_url is an absolute http or https URL with a host and without a
//     username or password;
//   - priority and weight are not negative;
//   - models is not empty, every alias and every upstream model is
//     non-empty, and no alias appears twice;
//   - api_key may be empty: keyless local upstreams are valid.
//
// Every error message names the offending field and value. It reaches the
// caller's user as is (InvalidArgs), so it must make sense without the
// request next to it.
func validateSource(src store.Source, models []store.ModelMapping) (store.Source, []store.ModelMapping, error) {
	src.Name = strings.TrimSpace(src.Name)
	if src.Name == "" {
		return store.Source{}, nil, errors.New("name must not be empty")
	}
	if !slices.Contains(sourceTypes, src.Type) {
		return store.Source{}, nil, fmt.Errorf("type must be one of %s (got %q)",
			strings.Join(sourceTypes, ", "), src.Type)
	}
	base, err := checkBaseURL(src.BaseURL)
	if err != nil {
		return store.Source{}, nil, err
	}
	src.BaseURL = base
	src.APIKey = strings.TrimSpace(src.APIKey)
	if src.Priority < 0 {
		return store.Source{}, nil, fmt.Errorf("priority must not be negative (got %d)", src.Priority)
	}
	if src.Weight < 0 {
		return store.Source{}, nil, fmt.Errorf("weight must not be negative (got %d)", src.Weight)
	}
	mappings, err := checkSourceModels(models)
	if err != nil {
		return store.Source{}, nil, err
	}
	return src, mappings, nil
}

// checkBaseURL validates a source's base_url and returns it without
// surrounding whitespace. It must be an absolute http or https URL with a
// host. A username or password embedded in it is refused: the URL is handed
// out by ListSources, so a credential belongs in api_key only.
func checkBaseURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("base_url must not be empty")
	}
	// The scheme is checked on the text itself: a value written without one
	// (host:port/path) does not even parse as a URL, and "must start with
	// http:// or https://" says more than a parse error.
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "", fmt.Errorf("base_url must start with http:// or https:// (got %q)", s)
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("base_url is not a valid URL (got %q)", s)
	}
	if u.Host == "" {
		return "", fmt.Errorf("base_url must include a host (got %q)", s)
	}
	if u.User != nil {
		return "", errors.New("base_url must not contain a username or password; pass the credential as api_key")
	}
	return s, nil
}

// checkSourceModels validates the alias → upstream model mappings of one
// source and returns them with alias and upstream model trimmed. A source
// needs at least one model, every alias and every upstream model is
// non-empty, and an alias is listed once at most: requests are routed by
// alias, so a second mapping for the same alias could never be reached.
// Models are numbered from 1 in the order they are given.
func checkSourceModels(models []store.ModelMapping) ([]store.ModelMapping, error) {
	if len(models) == 0 {
		return nil, errors.New("at least one model is required")
	}
	out := make([]store.ModelMapping, 0, len(models))
	seen := make(map[string]bool, len(models))
	for i, m := range models {
		alias := strings.TrimSpace(m.Alias)
		if alias == "" {
			return nil, fmt.Errorf("model %d: alias must not be empty", i+1)
		}
		upstream := strings.TrimSpace(m.UpstreamModel)
		if upstream == "" {
			return nil, fmt.Errorf("model %q: upstream model must not be empty", alias)
		}
		if seen[alias] {
			return nil, fmt.Errorf("model alias %q is listed twice", alias)
		}
		seen[alias] = true
		out = append(out, store.ModelMapping{Alias: alias, UpstreamModel: upstream})
	}
	return out, nil
}

// validateKeyLimits checks the JSON payload shared by IssueKey (its limits
// argument) and UpdateKey (its patch) and returns it normalised: models in
// its stored spelling, aid without surrounding whitespace. Fields the
// caller left out stay nil. Limits are passed through as sent — 0 means
// unlimited, a negative one is refused.
func validateKeyLimits(req keyLimitsReq) (keyLimitsReq, error) {
	if req.Models != nil {
		models, err := checkModelAllowList(*req.Models)
		if err != nil {
			return keyLimitsReq{}, err
		}
		req.Models = &models
	}
	for _, lim := range []struct {
		name string
		v    *int64
	}{{"rpm", req.RPM}, {"tpm", req.TPM}, {"daily_tokens", req.DailyTokens}} {
		if lim.v != nil && *lim.v < 0 {
			return keyLimitsReq{}, fmt.Errorf("%s must not be negative (got %d); 0 means unlimited",
				lim.name, *lim.v)
		}
	}
	if req.AID != nil {
		aid := strings.TrimSpace(*req.AID)
		req.AID = &aid
	}
	return req, nil
}

// checkModelAllowList validates the wire spelling of a key's model
// allow-list and returns the spelling that is stored: "*" for unrestricted,
// otherwise the aliases trimmed and joined by single commas; "" means
// unrestricted. No entry may be empty and no alias may appear twice. "*"
// cannot be combined with named aliases: the gateway reads "*" as "every
// alias" only when it is the whole list, and a "*" next to named aliases
// would never match anything.
func checkModelAllowList(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "*", nil
	}
	entries := strings.Split(s, ",")
	seen := make(map[string]bool, len(entries))
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		alias := strings.TrimSpace(entry)
		if alias == "" {
			return "", fmt.Errorf("models has an empty entry (got %q)", raw)
		}
		if alias == "*" && len(entries) > 1 {
			return "", fmt.Errorf(`models cannot combine "*" with named aliases (got %q)`, raw)
		}
		if seen[alias] {
			return "", fmt.Errorf("models lists %q twice", alias)
		}
		seen[alias] = true
		out = append(out, alias)
	}
	return strings.Join(out, ","), nil
}

// limitOrNil converts a validated limit into what the store persists for
// "unlimited": a nil pointer. The wire spelling 0 becomes nil; any positive
// value is kept.
func limitOrNil(v *int64) *int64 {
	if v == nil || *v == 0 {
		return nil
	}
	return v
}

// decodePayload unmarshals one JSON payload into dst. Payloads that are not
// valid JSON are reported with the raw decoding error; a field carrying the
// wrong JSON type is reported by its JSON path and the kind of value found
// there, because the message reaches the user as is: "priority must be a
// whole number (got string)", "models.0.alias must be a string (got number)".
// method names the D-Bus method in the message.
func decodePayload(method, raw string, dst any) *dbus.Error {
	err := json.Unmarshal([]byte(raw), dst)
	if err == nil {
		return nil
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		return invalidArgs("%s must be %s (got %s)", typeErr.Field, jsonTypeName(typeErr.Type), typeErr.Value)
	}
	return invalidArgs("%s: bad json: %v", method, err)
}

// jsonTypeName names the JSON value that a Go field of type t accepts.
func jsonTypeName(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Bool:
		return "true or false"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "a whole number"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.String:
		return "a string"
	case reflect.Slice, reflect.Array:
		return "a list"
	case reflect.Struct, reflect.Map:
		return "an object"
	}
	return t.Kind().String()
}
