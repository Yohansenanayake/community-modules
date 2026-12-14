// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"
)

// funcs adds to text/template's built-ins, which include urlquery. None reads env vars or files.
var funcs = template.FuncMap{
	// pgpass escapes \ and : for one field of a pgpass line.
	"pgpass": strings.NewReplacer(`\`, `\\`, `:`, `\:`).Replace,
	"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	},
	"b64enc": func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
	// default fills an empty value: {{.Vars.PORT | default "5432"}}.
	"default": func(def, v string) string {
		if v == "" {
			return def
		}
		return v
	},
}

// Parse parses an output's template.
func Parse(name, text string) (*template.Template, error) {
	return template.New(name).Option("missingkey=error").Funcs(funcs).Parse(text)
}

// Render renders an output's file. A nil template gives the raw token.
func Render(t *template.Template, tok Token, vars map[string]string) ([]byte, error) {
	if t == nil {
		return []byte(tok.Value), nil
	}
	var buf bytes.Buffer
	err := t.Execute(&buf, struct {
		Token  string
		Expiry string
		Vars   map[string]string
	}{tok.Value, tok.Expiry.UTC().Format(time.RFC3339), vars})
	return buf.Bytes(), err
}

// WriteFile replaces path atomically with a 0600 file.
func WriteFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
