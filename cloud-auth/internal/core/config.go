// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"text/template"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	configFileEnv     = "CLOUDAUTH_CONFIG_FILE"
	healthAddrEnv     = "CLOUDAUTH_HEALTH_ADDR"
	defaultHealthAddr = ":8686"
	varPrefix         = "CLOUDAUTH_VAR_"
)

// Config is the checked config file and the values its templates read.
type Config struct {
	TokenFiles []TokenFile
	Vars       map[string]string
	UnusedVars []string // set, but no template reads them
	HealthAddr string   // where the probes and metrics are served
}

// TokenFile is a checked tokenFiles entry: one file the plugin writes.
type TokenFile struct {
	Path      string
	TokenType string
	Settings  map[string]any // the token type's block, for the startup log
	Source    TokenSource
	template  *template.Template
}

// Load reads the file named by CLOUDAUTH_CONFIG_FILE and the CLOUDAUTH_VAR_*
// values from environ, then checks them and the cloud's own env vars. The
// error lists every problem.
func Load(environ []string, cloud Cloud) (*Config, error) {
	cfg, err := readConfig(environ, cloud)
	if err := errors.Join(cloud.CheckEnv(), err); err != nil {
		return nil, err
	}
	return cfg, nil
}

func readConfig(environ []string, cloud Cloud) (*Config, error) {
	var file string
	healthAddr := defaultHealthAddr
	vars := map[string]string{}
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		switch name, isVar := strings.CutPrefix(k, varPrefix); {
		case k == configFileEnv:
			file = v
		case k == healthAddrEnv && v != "":
			healthAddr = v
		case isVar && name != "":
			vars[name] = v
		}
	}
	if file == "" {
		return nil, errors.New(configFileEnv + " is not set")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	cfg, err := parseConfig(data, vars, cloud)
	if err != nil {
		return nil, fmt.Errorf("config %s:\n%w", file, err)
	}
	cfg.HealthAddr = healthAddr
	return cfg, nil
}

func parseConfig(data []byte, vars map[string]string, cloud Cloud) (*Config, error) {
	var raw struct {
		TokenFiles []map[string]yaml.Node `yaml:"tokenFiles"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(raw.TokenFiles) == 0 {
		return nil, errors.New("no tokenFiles configured")
	}

	cfg := &Config{Vars: vars}
	var problems []error
	usedVars := map[string]bool{}
	paths := map[string]int{}
	for i, entry := range raw.TokenFiles {
		addProblem := func(format string, a ...any) {
			problems = append(problems, fmt.Errorf("tokenFiles[%d]: "+format, append([]any{i}, a...)...))
		}
		var tf TokenFile
		var rawTemplate string
		var tokenTypes []string
		pathOK, unknownKey := false, false
		for _, key := range slices.Sorted(maps.Keys(entry)) {
			node := entry[key]
			switch {
			case key == "path":
				if err := node.Decode(&tf.Path); err != nil {
					addProblem("path: %v", err)
				} else {
					pathOK = true
				}
			case key == "template":
				if err := node.Decode(&rawTemplate); err != nil {
					addProblem("template: %v", err)
				}
			case slices.Contains(cloud.TokenTypes(), key):
				tokenTypes = append(tokenTypes, key)
			default:
				addProblem("unknown key %q; a token file takes path, template and one of: %s",
					key, strings.Join(cloud.TokenTypes(), ", "))
				unknownKey = true
			}
		}

		switch {
		case !pathOK:
			if _, ok := entry["path"]; !ok {
				addProblem("path is required")
			} // else its decode error is reported above
		case tf.Path == "":
			addProblem("path is required")
		case !filepath.IsAbs(tf.Path):
			addProblem("path %q must be absolute", tf.Path)
		default:
			tf.Path = filepath.Clean(tf.Path)
			if j, dup := paths[tf.Path]; dup {
				addProblem("path %s is already tokenFiles[%d]'s", tf.Path, j)
			}
			paths[tf.Path] = i
		}

		switch {
		case len(tokenTypes) > 1:
			addProblem("set one token type, not %s", strings.Join(tokenTypes, " and "))
		case len(tokenTypes) == 1:
			node := entry[tokenTypes[0]]
			ts, err := cloud.NewTokenSource(tokenTypes[0], strictSettingsDecoder(&node))
			if err != nil {
				addProblem("%s: %v", tokenTypes[0], err)
			}
			tf.Source, tf.TokenType = ts, tokenTypes[0]
			_ = node.Decode(&tf.Settings) // NewTokenSource reports a bad block
		case !unknownKey:
			addProblem("no token type; set one of: %s", strings.Join(cloud.TokenTypes(), ", "))
		}

		t, err := parseTemplate(tf.Path, rawTemplate)
		if err != nil {
			addProblem("%v", err)
		} else {
			missing := false
			for _, name := range templateVars(t) {
				usedVars[name] = true
				if _, ok := vars[name]; !ok {
					addProblem("template reads .Vars.%s, but %s%s is not set", name, varPrefix, name)
					missing = true
				}
			}
			if !missing {
				if err := testRender(t, vars); err != nil {
					addProblem("%v", err)
				}
			}
			tf.template = t
		}
		cfg.TokenFiles = append(cfg.TokenFiles, tf)
	}
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}

	for _, name := range slices.Sorted(maps.Keys(vars)) {
		if !usedVars[name] {
			cfg.UnusedVars = append(cfg.UnusedVars, varPrefix+name)
		}
	}
	return cfg, nil
}

// strictSettingsDecoder decodes a token type's settings block into a struct
// and, like the rest of the file, rejects keys the struct has no yaml tag for.
func strictSettingsDecoder(n *yaml.Node) func(any) error {
	return func(v any) error {
		t := reflect.TypeOf(v).Elem()
		if t.Kind() != reflect.Struct {
			return n.Decode(v)
		}
		if n.Kind != yaml.MappingNode {
			return errors.New("must be a block of settings")
		}
		known := map[string]bool{}
		for i := range t.NumField() {
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
			known[name] = true
		}
		var unknown []string
		for i := 0; i < len(n.Content); i += 2 {
			if key := n.Content[i].Value; !known[key] {
				unknown = append(unknown, fmt.Sprintf("%q", key))
			}
		}
		if len(unknown) > 0 {
			return fmt.Errorf("unknown key %s", strings.Join(unknown, ", "))
		}
		return n.Decode(v)
	}
}

// testRender renders t with two different tokens: a template whose output
// doesn't change never writes the token.
func testRender(t *template.Template, vars map[string]string) error {
	expiry := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a, err := render(t, Token{Value: "test-token-a", Expiry: expiry}, vars)
	if err != nil {
		return err
	}
	b, err := render(t, Token{Value: "test-token-b", Expiry: expiry}, vars)
	if err != nil {
		return err
	}
	if bytes.Equal(a, b) {
		return errors.New("template doesn't write the token")
	}
	return nil
}
