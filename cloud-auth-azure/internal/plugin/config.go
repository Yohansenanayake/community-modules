// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"
)

// VarPrefix marks the env vars that become {{.Vars.NAME}}.
const VarPrefix = "CLOUDAUTH_VAR_"

// Token is a cloud token and when it expires.
type Token struct {
	Value  string
	Expiry time.Time
}

// Source exchanges the pod's identity for tokens. Each cloud image has one.
type Source interface {
	// Cloud names the source, for logs and cloudauth_info.
	Cloud() string
	// Check returns a problem with an output's kind and its value, or nil.
	Check(kind string, value any) error
	// Fetch gets a new token for the kind, never a cached one.
	Fetch(ctx context.Context, kind string, value any) (Token, error)
}

// Output is one file the plugin keeps up to date.
type Output struct {
	Path     string
	Kind     string
	Value    any
	Template *template.Template // nil writes the raw token
}

// Config is the parsed and checked config file.
type Config struct {
	Outputs []Output
	Vars    map[string]string
	// Unused lists values no template names, likely typos.
	Unused []string
}

var varRef = regexp.MustCompile(`\.Vars\.([A-Za-z_][A-Za-z0-9_]*)`)

// VarsFromEnv collects CLOUDAUTH_VAR_<NAME> into NAME -> value.
func VarsFromEnv(environ []string) map[string]string {
	vars := map[string]string{}
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		if name, ok := strings.CutPrefix(k, VarPrefix); ok && name != "" {
			vars[name] = v
		}
	}
	return vars
}

// Load reads and checks the config file. The error lists every problem found.
func Load(data []byte, vars map[string]string, src Source) (*Config, error) {
	var raw struct {
		Version int              `yaml:"version"`
		Outputs []map[string]any `yaml:"outputs"`
	}
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("config file: %w", err)
	}

	var problems []string
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }

	if raw.Version != 1 {
		add("version: got %d, want 1", raw.Version)
	}
	if len(raw.Outputs) == 0 {
		add("outputs: at least one is required")
	}

	cfg := &Config{Vars: vars}
	used := map[string]bool{}
	seen := map[string]int{}
	for i, o := range raw.Outputs {
		where := fmt.Sprintf("outputs[%d]", i)
		out := Output{}

		path, _ := o["path"].(string)
		switch {
		case path == "":
			add("%s.path: required", where)
		case !filepath.IsAbs(path):
			add("%s.path: %q isn't absolute", where, path)
		default:
			out.Path = filepath.Clean(path)
			if j, dup := seen[out.Path]; dup {
				add("%s.path: %q is also outputs[%d].path", where, path, j)
			}
			seen[out.Path] = i
		}

		var kinds []string
		for k := range o {
			if k != "path" && k != "template" {
				kinds = append(kinds, k)
			}
		}
		sort.Strings(kinds)
		if len(kinds) != 1 {
			add("%s: needs exactly one token kind, got %v", where, kinds)
		} else {
			out.Kind, out.Value = kinds[0], o[kinds[0]]
			if err := src.Check(out.Kind, out.Value); err != nil {
				add("%s.%s: %v", where, out.Kind, err)
			}
		}

		if t, ok := o["template"]; ok {
			text, isStr := t.(string)
			if !isStr || text == "" {
				add("%s.template: must be a non-empty string", where)
			} else {
				missing := false
				for _, m := range varRef.FindAllStringSubmatch(text, -1) {
					used[m[1]] = true
					if _, ok := vars[m[1]]; !ok {
						missing = true
						add("%s.template: names .Vars.%s, but %s%s isn't set", where, m[1], VarPrefix, m[1])
					}
				}
				// With a value missing, the test render would only repeat that problem.
				tmpl, err := Parse(out.Path, text)
				if err == nil && !missing {
					err = testRender(tmpl, vars)
				}
				if err != nil {
					add("%s.template: %v", where, err)
				}
				out.Template = tmpl
			}
		}
		cfg.Outputs = append(cfg.Outputs, out)
	}

	for name := range vars {
		if !used[name] {
			cfg.Unused = append(cfg.Unused, name)
		}
	}
	sort.Strings(cfg.Unused)

	if len(problems) > 0 {
		return nil, errors.New("config file has problems:\n  - " + strings.Join(problems, "\n  - "))
	}
	return cfg, nil
}

// testRender renders with two different tokens: the template must run and use .Token.
func testRender(t *template.Template, vars map[string]string) error {
	exp := time.Now()
	a, err := Render(t, Token{Value: "probe-token-a", Expiry: exp}, vars)
	if err != nil {
		return err
	}
	b, err := Render(t, Token{Value: "probe-token-b", Expiry: exp}, vars)
	if err != nil {
		return err
	}
	if string(a) == string(b) {
		return errors.New("doesn't use .Token")
	}
	return nil
}

// LoadFile reads the config file at path.
func LoadFile(path string, vars map[string]string, src Source) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config file: %w", err)
	}
	return Load(data, vars, src)
}
