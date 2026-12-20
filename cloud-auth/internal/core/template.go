// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
	"time"
)

// data holds the template's inputs.
type data struct {
	Token  string
	Expiry string // RFC 3339, UTC
	Vars   map[string]string
}

// funcs extend text/template's built-ins. None may read env vars or files.
var funcs = template.FuncMap{
	"pgpass": strings.NewReplacer(`\`, `\\`, `:`, `\:`).Replace,
	"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	},
	"b64enc": func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
	"default": func(def, v string) string {
		if v == "" {
			return def
		}
		return v
	},
}

// parseTemplate parses the template of the tokenFile at the given path, so its errors
// name the file. Empty text means the raw token.
func parseTemplate(path, text string) (*template.Template, error) {
	if text == "" {
		text = "{{.Token}}"
	}
	return template.New(path).Option("missingkey=error").Funcs(funcs).Parse(text)
}

func render(t *template.Template, tok Token, vars map[string]string) ([]byte, error) {
	var b bytes.Buffer
	d := data{Token: tok.Value, Expiry: tok.Expiry.UTC().Format(time.RFC3339), Vars: vars}
	if err := t.Execute(&b, d); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// templateVars returns the sorted NAMEs of every .Vars.NAME and $.Vars.NAME
// in t. It can't see a value read inside {{with .Vars}}, as in
// {{with .Vars}}{{.NAME}}{{end}}; if that value is missing, the startup test
// render still fails.
func templateVars(t *template.Template) []string {
	var names []string
	seen := map[string]bool{}
	add := func(ident []string) {
		if len(ident) >= 2 && ident[0] == "Vars" && !seen[ident[1]] {
			seen[ident[1]] = true
			names = append(names, ident[1])
		}
	}
	var walk func(parse.Node)
	branch := func(b *parse.BranchNode) {
		walk(b.Pipe)
		walk(b.List)
		walk(b.ElseList)
	}
	walk = func(n parse.Node) {
		switch n := n.(type) {
		case *parse.ListNode:
			if n != nil {
				for _, c := range n.Nodes {
					walk(c)
				}
			}
		case *parse.PipeNode:
			if n != nil {
				for _, c := range n.Cmds {
					walk(c)
				}
			}
		case *parse.CommandNode:
			for _, a := range n.Args {
				walk(a)
			}
		case *parse.ActionNode:
			walk(n.Pipe)
		case *parse.TemplateNode:
			walk(n.Pipe)
		case *parse.IfNode:
			branch(&n.BranchNode)
		case *parse.RangeNode:
			branch(&n.BranchNode)
		case *parse.WithNode:
			branch(&n.BranchNode)
		case *parse.ChainNode:
			walk(n.Node)
		case *parse.FieldNode:
			add(n.Ident)
		case *parse.VariableNode:
			if n.Ident[0] == "$" {
				add(n.Ident[1:])
			}
		}
	}
	for _, tt := range t.Templates() {
		if tt.Tree != nil {
			walk(tt.Root)
		}
	}
	slices.Sort(names) // Templates() comes from a map
	return names
}
