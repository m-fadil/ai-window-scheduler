// Package provider implements HTTP inference and per-account credential storage.
package provider

import "strconv"

// Params are the per-account request settings.
type Params struct {
	Model, Effort, Prompt string
	// NoRefresh uses the imported access token even if its advisory expiry has passed.
	NoRefresh bool
}

// Spec identifies a provider and its built-in model, if any.
type Spec struct {
	Name               string
	DefaultModel       string
	credentialFilename string
}

var specs = map[string]*Spec{
	codexSpec.Name:  codexSpec,
	claudeSpec.Name: claudeSpec,
	customSpec.Name: customSpec,
}

// Get returns the spec for a provider name.
func Get(name string) (*Spec, bool) { s, ok := specs[name]; return s, ok }

// FormatInt renders 1234567 as "1,234,567".
func FormatInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	var out [26]byte
	i, groups := len(out), 0
	for j := len(s) - 1; j >= 0; j-- {
		if groups == 3 && s[j] != '-' {
			i--
			out[i] = ','
			groups = 0
		}
		i--
		out[i] = s[j]
		groups++
	}
	return string(out[i:])
}
