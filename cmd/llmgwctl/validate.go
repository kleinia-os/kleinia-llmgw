package main

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"kleinia.io/llmgw/internal/store"
)

// sourceTypes lists the upstream protocols a source can speak, in the order
// they are named in error messages and help. The gateway resolves a
// source's type against this list when it builds the upstream codec, so a
// source stored with any other type can never serve a request.
var sourceTypes = []string{"openai", "openai-responses", "anthropic"}

// sourceTypeList is sourceTypes as the "a, b, c" spelling of error messages.
func sourceTypeList() string { return strings.Join(sourceTypes, ", ") }

// checkSourceType requires typ to be one of sourceTypes.
func checkSourceType(typ string) error {
	if !slices.Contains(sourceTypes, typ) {
		return fmt.Errorf("--type must be one of %s (got %q)", sourceTypeList(), typ)
	}
	return nil
}

// checkBaseURL requires base to be an absolute http or https URL with a
// host and without a username or password, and returns it without
// surrounding whitespace. A credential cannot hide in the URL: "source
// list" prints it.
func checkBaseURL(base string) (string, error) {
	s := strings.TrimSpace(base)
	if s == "" {
		return "", errors.New("--base must not be empty")
	}
	// The scheme is checked on the text itself: a value written without one
	// (host:port/path) does not even parse as a URL, and naming the scheme
	// says more than a parse error.
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "", fmt.Errorf("--base must start with http:// or https:// (got %q)", s)
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("--base is not a valid URL (got %q)", s)
	}
	if u.Host == "" {
		return "", fmt.Errorf("--base must include a host (got %q)", s)
	}
	if u.User != nil {
		return "", errors.New("--base must not contain a username or password; pass the credential with --key")
	}
	return s, nil
}

// checkNonNegative rejects a negative value for a whole-number flag. flag
// is the flag's name without the leading dashes.
func checkNonNegative(flag string, v int64) error {
	if v < 0 {
		return fmt.Errorf("--%s must be 0 or greater (got %d)", flag, v)
	}
	return nil
}

// parseModelFlag parses one --model value: alias=upstream, or a bare name
// that serves as both the alias and the upstream model. Alias and upstream
// model are returned without surrounding whitespace.
func parseModelFlag(v string) (store.ModelMapping, error) {
	alias, upstream, mapped := strings.Cut(v, "=")
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return store.ModelMapping{}, errors.New("--model needs an alias before \"=\"")
	}
	if !mapped {
		upstream = alias
	}
	upstream = strings.TrimSpace(upstream)
	if upstream == "" {
		return store.ModelMapping{}, fmt.Errorf("--model %q needs an upstream model after \"=\"", alias)
	}
	return store.ModelMapping{Alias: alias, UpstreamModel: upstream}, nil
}

// parseModelFlags parses every --model value of "source add". At least one
// model is required and an alias may be given once: requests are routed by
// alias, so a second mapping for the same alias could never be reached.
func parseModelFlags(values []string) ([]store.ModelMapping, error) {
	if len(values) == 0 {
		return nil, errors.New("at least one --model is required")
	}
	out := make([]store.ModelMapping, 0, len(values))
	for _, v := range values {
		m, err := parseModelFlag(v)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(out, func(e store.ModelMapping) bool { return e.Alias == m.Alias }) {
			return nil, fmt.Errorf("--model lists the alias %q twice", m.Alias)
		}
		out = append(out, m)
	}
	return out, nil
}

// checkModelList validates --models, the model allow-list of a key, and
// returns it in the spelling that is stored: "*" alone, or the aliases
// trimmed and joined by single commas. No entry may be empty and no alias
// may appear twice. "*" cannot be combined with named aliases: the gateway
// reads "*" as "every alias" only when it is the whole list.
func checkModelList(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New(`--models must be "*" or a comma-separated list of aliases`)
	}
	entries := strings.Split(s, ",")
	seen := make(map[string]bool, len(entries))
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		alias := strings.TrimSpace(entry)
		if alias == "" {
			return "", fmt.Errorf("--models has an empty entry (got %q)", raw)
		}
		if alias == "*" && len(entries) > 1 {
			return "", fmt.Errorf(`--models cannot combine "*" with named aliases (got %q)`, raw)
		}
		if seen[alias] {
			return "", fmt.Errorf("--models lists %q twice", alias)
		}
		seen[alias] = true
		out = append(out, alias)
	}
	return strings.Join(out, ","), nil
}
