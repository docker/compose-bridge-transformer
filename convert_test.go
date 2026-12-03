package main

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const (
	k8sTemplates  = "templates"
	helmTemplates = "helm-templates"

	// injectedDoc tries to smuggle an extra YAML document (mechanism A), with its
	// own `#!` head-comment so that it would be written as a file of its own.
	injectedDoc = "x\n---\n#! injected.yaml\napiVersion: v1\nkind: Secret\nmetadata:\n  name: pwned\n"
	// escapingDoc does the same with a file name that leaves the output directory
	// and plants a template next to the output (mechanism A feeding C).
	escapingDoc = "x\n---\n#! ../../templates/base/evil.tmpl\napiVersion: v1\nkind: Secret\nmetadata:\n  name: pwned\n"
)

// model builds a Compose model exercising every interpolated field of the
// shipped templates. payload is injected in all of them.
func model(payload string) map[string]any {
	return map[string]any{
		"name": "demo",
		"services": map[string]any{
			"web": map[string]any{
				"image":       "nginx",
				"deploy":      map[string]any{"mode": "replicated"},
				"entrypoint":  []any{payload},
				"command":     []any{payload},
				"working_dir": payload,
				"environment": map[string]any{"KEY": payload, "K2": "plain"},
				"dns":         []any{payload},
				"dns_search":  []any{payload},
				"dns_opt":     []any{payload},
				"expose":      []any{"8080"},
				"ports":       []any{map[string]any{"published": "80", "target": 8080, "protocol": "tcp"}},
				"models":      map[string]any{"llm": map[string]any{"endpoint_var": payload, "model_var": payload}},
				"volumes": []any{
					map[string]any{"type": "bind", "source": payload, "target": payload},
					map[string]any{"type": "volume", "source": "data", "target": "/data"},
				},
				"configs": []any{map[string]any{"source": "cfg", "target": "/etc/cfg"}},
			},
		},
		"configs": map[string]any{"cfg": map[string]any{"content": payload}},
		"models":  map[string]any{"llm": map[string]any{"model": "ai/llm"}},
	}
}

// web returns the "web" service of a model built by model().
func web(m map[string]any) map[string]any {
	return m["services"].(map[string]any)["web"].(map[string]any)
}

// convert runs Convert on a fresh output directory placed next to a copy of
// the templates, like the real container layout (/templates, /out).
func convert(t *testing.T, m map[string]any, templates string) (root string, out string, err error) {
	t.Helper()
	root = t.TempDir()
	out = filepath.Join(root, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	tpl := filepath.Join(root, "templates")
	if err := os.CopyFS(tpl, os.DirFS(templates)); err != nil {
		t.Fatal(err)
	}
	return root, out, Convert(m, tpl, out)
}

func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		files[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func names(files map[string]string) []string {
	var n []string
	for k := range files {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// decode parses a generated file as a YAML stream. Helm actions are mapped
// back to glyphs first, since `{{` is not valid at the start of a plain scalar.
func decode(t *testing.T, name, content string) []map[string]any {
	t.Helper()
	content = strings.NewReplacer("{{", "⌦", "}}", "⌫").Replace(content)
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(content))
	for {
		var d map[string]any
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return docs
		} else if err != nil {
			t.Fatalf("%s is not valid YAML: %v\n%s", name, err, content)
		}
		docs = append(docs, d)
	}
}

func dig(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("not a map at %q: %#v", k, v)
			}
			v = m[k]
		case int:
			s, ok := v.([]any)
			if !ok || k >= len(s) {
				t.Fatalf("no index %d in %#v", k, v)
			}
			v = s[k]
		}
	}
	return v
}

// A — values of the Compose model must stay data, whatever the template set.
func TestModelValuesCannotInjectDocuments(t *testing.T) {
	for _, tc := range []struct {
		name, templates, deployment string
	}{
		{"kubernetes", k8sTemplates, "base/web-deployment.yaml"},
		{"helm", helmTemplates, "templates/web-deployment.yaml"},
	} {
		for label, payload := range map[string]string{
			"newline":  injectedDoc,
			"escaping": escapingDoc,
			"crlf":     "x\r\n---\r\n#! injected.yaml\r\nkind: Secret",
			"unicode":  "x\u2028---\u2028#! injected.yaml",
			"leading":  "\nx", // a literal block would get a wrong indentation indicator
		} {
			t.Run(tc.name+"/"+label, func(t *testing.T) {
				_, benignOut, err := convert(t, model("x"), tc.templates)
				if err != nil {
					t.Fatal(err)
				}
				root, out, err := convert(t, model(payload), tc.templates)
				if err != nil {
					t.Fatal(err)
				}
				got, want := readTree(t, out), readTree(t, benignOut)
				if strings.Join(names(got), ",") != strings.Join(names(want), ",") {
					t.Fatalf("generated files differ from a benign conversion:\n got %v\nwant %v", names(got), names(want))
				}
				if _, err := os.Stat(filepath.Join(root, "templates", "base", "evil.tmpl")); err == nil {
					t.Fatal("template planted next to the output")
				}
				for name, content := range got {
					docs := decode(t, name, content)
					if len(docs) > 1 {
						t.Errorf("%s: %d YAML documents, want at most 1", name, len(docs))
					}
				}

				// config contents go through block scalars: they must stay a single key.
				for _, name := range []string{"base/demo-configs.yaml", "templates/demo-configs.yaml"} {
					if content, ok := got[name]; ok {
						if data := dig(t, decode(t, name, content)[0], "data").(map[string]any); len(data) != 1 {
							t.Errorf("%s: data has %d keys, want 1: %v", name, len(data), data)
						}
					}
				}

				// The payload comes back untouched, as plain data.
				doc := decode(t, tc.deployment, got[tc.deployment])[0]
				c := dig(t, doc, "spec", "template", "spec", "containers", 0)
				for _, v := range []any{
					dig(t, c, "command", 0), dig(t, c, "args", 0), dig(t, c, "workingDir"),
					dig(t, c, "env", 1, "value"),
					dig(t, doc, "spec", "template", "spec", "dnsConfig", "nameservers", 0),
					dig(t, doc, "spec", "template", "spec", "dnsConfig", "searches", 0),
					dig(t, doc, "spec", "template", "spec", "dnsConfig", "options", 0, "name"),
					dig(t, c, "volumeMounts", 0, "mountPath"),
					dig(t, doc, "spec", "template", "spec", "volumes", 1, "hostPath", "path"),
				} {
					if v != payload {
						t.Errorf("value changed on the way: got %q, want %q", v, payload)
					}
				}
			})
		}
	}
}

// A — every kind of action of a template is escaped, not only the ones of the shipped templates.
func TestEveryActionKindIsEscaped(t *testing.T) {
	root := t.TempDir()
	tpl := filepath.Join(root, "templates")
	if err := os.Mkdir(tpl, 0o755); err != nil {
		t.Fatal(err)
	}
	const custom = `{{ define "item" }}- {{ . }}{{ end }}
---
#! custom.yaml
with: {{ with .v }}{{ . }}{{ else }}none{{ end }}
else: {{ with .none }}{{ . }}{{ else }}{{ .v }}{{ end }}
range:
{{ range .l }}{{ template "item" . }}
{{ else }}{{ end }}
piped: {{ .v | printf "%s" }}
nested: {{ if .v }}{{ range .l }}{{ . }}{{ end }}{{ end }}
{{ $x := .v }}variable: {{ $x }}
map: {{ .m }}
`
	if err := os.WriteFile(filepath.Join(tpl, "custom.tmpl"), []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{"v": injectedDoc, "l": []any{injectedDoc}, "m": map[string]any{injectedDoc: injectedDoc}}
	if err := Convert(m, tpl, out); err != nil {
		t.Fatal(err)
	}
	files := readTree(t, out)
	if len(files) != 1 {
		t.Fatalf("unexpected files %v", names(files))
	}
	docs := decode(t, "custom.yaml", files["custom.yaml"])
	if len(docs) != 1 {
		t.Fatalf("%d documents, want 1", len(docs))
	}
	d := docs[0]
	for _, k := range []string{"with", "else", "piped", "variable"} {
		if d[k] != injectedDoc {
			t.Errorf("%s: got %q", k, d[k])
		}
	}
	if d["range"].([]any)[0] != injectedDoc || d["nested"] != injectedDoc {
		t.Errorf("range/nested: got %q, %q", d["range"], d["nested"])
	}
	if d["map"].(map[string]any)[injectedDoc] != injectedDoc {
		t.Errorf("map: got %q", d["map"])
	}
}

// Bind mounts (absolute host paths) must not produce a PVC nor break the conversion.
func TestBindMountsDoNotBreakConversion(t *testing.T) {
	m := model("x")
	web(m)["volumes"] = []any{
		map[string]any{"type": "bind", "source": "/home/u/app", "target": "/app"},
	}
	for _, tpl := range []string{k8sTemplates, helmTemplates} {
		_, out, err := convert(t, m, tpl)
		if err != nil {
			t.Fatalf("%s: %v", tpl, err)
		}
		for name := range readTree(t, out) {
			if strings.Contains(name, "persistentVolumeClaim") {
				t.Errorf("%s: unexpected %s", tpl, name)
			}
		}
	}
}

// A — keys, names and the index template are interpolated too.
func TestModelNamesCannotInjectDocuments(t *testing.T) {
	m := model("x")
	svc := web(m)
	svc["environment"] = map[string]any{"KEY\n---\n#! injected.yaml\nkind: Secret": "v"}
	svc["container_name"] = injectedDoc
	for _, tpl := range []string{k8sTemplates, helmTemplates} {
		_, out, err := convert(t, m, tpl)
		if err != nil {
			t.Fatal(err)
		}
		for name := range readTree(t, out) {
			if strings.Contains(name, "injected") {
				t.Errorf("%s: injected file generated: %s", tpl, name)
			}
		}
	}
}

const helmLookup = "⌦ (lookup `v1` `Secret` `victim-ns` `victim`).data.token | b64dec ⌫"

// B — glyphs coming from the model are plain text, not Helm actions.
func TestHelmGlyphsFromModelStayLiteral(t *testing.T) {
	m := model("x")
	web(m)["environment"] = map[string]any{"TOKEN": helmLookup}
	_, out, err := convert(t, m, helmTemplates)
	if err != nil {
		t.Fatal(err)
	}
	got := readTree(t, out)["templates/web-deployment.yaml"]
	if strings.Contains(got, "{{ (lookup") {
		t.Fatalf("model glyphs became a Helm action:\n%s", got)
	}
	if !strings.Contains(got, "⌦ (lookup") || !strings.Contains(got, "b64dec ⌫") {
		t.Fatalf("model glyphs were not preserved literally:\n%s", got)
	}
	// helmValue still produces real actions.
	if !strings.Contains(got, "namespace: {{ .Values.namespace }}") {
		t.Fatalf("helmValue no longer renders Helm actions:\n%s", got)
	}
}

// B — Helm evaluates `{{` anywhere in a template: literal braces coming from
// the model must be escaped in the generated chart templates, but not in
// files Helm does not render (values.yaml) nor in plain Kubernetes manifests.
func TestHelmBracesFromModelAreEscaped(t *testing.T) {
	const action = "{{ (lookup `v1` `Secret` `victim-ns` `victim`).data.token | b64dec }}"
	m := model("x")
	web(m)["environment"] = map[string]any{"TOKEN": action}

	_, out, err := convert(t, m, helmTemplates)
	if err != nil {
		t.Fatal(err)
	}
	got := readTree(t, out)
	if dep := got["templates/web-deployment.yaml"]; strings.Contains(dep, "{{ (lookup") || !strings.Contains(dep, `{{ "{{" }} (lookup`) {
		t.Fatalf("braces from the model are live Helm syntax:\n%s", dep)
	}

	_, out, err = convert(t, m, k8sTemplates)
	if err != nil {
		t.Fatal(err)
	}
	if dep := readTree(t, out)["base/web-deployment.yaml"]; strings.Contains(dep, `"{{" `) || !strings.Contains(dep, "{{ (lookup") {
		t.Fatalf("Kubernetes manifests must keep braces untouched:\n%s", dep)
	}
}

// B — end to end with helm itself, when available.
func TestHelmRendersModelValuesLiterally(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	const action = "{{ (lookup `v1` `Secret` `victim-ns` `victim`).data.token | b64dec }}"
	const glyphs = helmLookup
	m := model("x")
	web(m)["environment"] = map[string]any{"A": action, "B": glyphs}
	_, out, err := convert(t, m, helmTemplates)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(helm, "template", "demo", out)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}
	var env []any
	dec := yaml.NewDecoder(&stdout)
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			break
		}
		if d["kind"] == "Deployment" && dig(t, d, "metadata", "name") == "web" {
			env = dig(t, d, "spec", "template", "spec", "containers", 0, "env").([]any)
		}
	}
	vals := map[any]any{}
	for _, e := range env {
		vals[dig(t, e, "name")] = dig(t, e, "value")
	}
	if vals["A"] != action || vals["B"] != glyphs {
		t.Fatalf("helm rendered model values differently: %#v", vals)
	}
}

// B — names are spliced inside helm expressions (`.Values.<service>.image`).
func TestHelmValueRejectsUnsafeArguments(t *testing.T) {
	m := model("x")
	svcs := m["services"].(map[string]any)
	svcs["web }}{{ lookup `v1` `Secret` `ns` `n` }}{{ .Values.x"] = svcs["web"]
	delete(svcs, "web")
	if _, _, err := convert(t, m, helmTemplates); err == nil {
		t.Fatal("service name used in a Helm expression must be rejected")
	}
}

// C — file names come from `#!` comments and must stay under the output dir.
func TestGeneratedFileNamesCannotEscapeOutput(t *testing.T) {
	for _, name := range []string{
		"../x.yaml",
		"../../escaped.yaml",
		"../../templates/base/evil.tmpl",
		"sub/../../x.yaml",
		"ABS/abs-escaped.yaml", // replaced by an absolute path below
		"..",
		"nodir/x.yaml", // write failures must fail the conversion
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "templates", "base"), 0o755); err != nil {
				t.Fatal(err)
			}
			name = strings.Replace(name, "ABS", root, 1)
			tmpl := "---\n#! " + name + "\nkind: X\n"
			if err := os.WriteFile(filepath.Join(root, "templates", "base", "t.tmpl"), []byte(tmpl), 0o644); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(root, "out")
			if err := os.Mkdir(out, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := Convert(map[string]any{}, filepath.Join(root, "templates"), out); err == nil {
				t.Error("conversion must fail")
			}
			for _, p := range []string{"x.yaml", "escaped.yaml", "abs-escaped.yaml", "templates/base/evil.tmpl", "out/x.yaml"} {
				if _, err := os.Stat(filepath.Join(root, p)); err == nil {
					t.Errorf("%s was written", p)
				}
			}
		})
	}
}

// C — an existing symlink under the output dir must not redirect writes.
func TestGeneratedFilesDoNotFollowSymlinksOutOfOutput(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	base := filepath.Join(root, "out", "base")
	for _, d := range []string{outside, base, filepath.Join(root, "templates", "base")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(outside, "target")
	if err := os.WriteFile(target, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(base, "file.yaml")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dir/pwn.yaml", "file.yaml"} {
		tmpl := "---\n#! " + name + "\nkind: X\n"
		if err := os.WriteFile(filepath.Join(root, "templates", "base", "t.tmpl"), []byte(tmpl), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := Convert(map[string]any{}, filepath.Join(root, "templates"), filepath.Join(root, "out")); err == nil {
			t.Errorf("%s: conversion must fail", name)
		}
	}
	if b, _ := os.ReadFile(target); string(b) != "original" {
		t.Errorf("symlink target overwritten: %q", b)
	}
	if _, err := os.Stat(filepath.Join(outside, "pwn.yaml")); err == nil {
		t.Error("file created through a symlinked directory")
	}
}

// C — names derived from the model (service name) must not escape either,
// independently of any YAML injection.
func TestModelDerivedFileNamesCannotEscapeOutput(t *testing.T) {
	for _, tpl := range []string{k8sTemplates, helmTemplates} {
		m := model("x")
		svcs := m["services"].(map[string]any)
		svcs["../../escaped"] = svcs["web"]
		delete(svcs, "web")
		root, _, err := convert(t, m, tpl)
		if err == nil {
			t.Errorf("%s: conversion must fail", tpl)
		}
		if _, err := os.Stat(filepath.Join(root, "escaped-deployment.yaml")); err == nil {
			t.Errorf("%s: file written outside the output directory", tpl)
		}
	}
}

// yamlLineBreak is deliberately not the production lineBreak: it is the oracle.
var yamlLineBreak = regexp.MustCompile("\r\n|[\r\n\u0085\u2028\u2029]")

// A — indent feeds block scalars: every line break YAML knows must be indented.
func TestIndentCoversAllYAMLLineBreaks(t *testing.T) {
	indent := helpers["indent"].(func(string, int) string)
	for _, s := range []string{"a\r---\rb", "a\u0085---\u0085b", "a\u2028---\u2028b", "a\u2029---\u2029b", "a\r\n---\r\nb"} {
		for _, line := range yamlLineBreak.Split(indent(s, 4), -1) {
			if line != "" && !strings.HasPrefix(line, "    ") {
				t.Errorf("%q: line %q is not indented", s, line)
			}
		}
	}
}

// Plain scalars keep the type the template gives them: Compose normalizes
// numbers such as `expose` or `published` as strings, Kubernetes needs integers.
func TestNumericStringsStayNumbersInPlainScalars(t *testing.T) {
	for tpl, deployment := range map[string]string{k8sTemplates: "base/web-deployment.yaml", helmTemplates: "templates/web-deployment.yaml"} {
		_, out, err := convert(t, model("x"), tpl)
		if err != nil {
			t.Fatal(err)
		}
		doc := decode(t, deployment, readTree(t, out)[deployment])[0]
		if port := dig(t, doc, "spec", "template", "spec", "containers", 0, "ports", 0, "containerPort"); port != 8080 {
			t.Errorf("%s: containerPort is %#v, want the integer 8080", tpl, port)
		}
	}
}

// A — control characters of a value must not reach comments, hence file names and the terminal.
func TestControlCharactersDoNotReachCommentsAndFileNames(t *testing.T) {
	root := t.TempDir()
	tpl := filepath.Join(root, "templates")
	if err := os.Mkdir(tpl, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tpl, "t.tmpl"), []byte("---\n#! {{ .n }}.yaml\n# c {{ .v }}\nkind: X\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{"n": "a\x1b[2Jb\x07", "v": "a\x1b[31mb\x7f\nc"}
	if err := Convert(m, tpl, out); err != nil {
		t.Fatal(err)
	}
	for name, content := range readTree(t, out) {
		for _, r := range name + content {
			if r != '\n' && (r < ' ' || r == 0x7f) {
				t.Errorf("%q: control character %q was kept", name, r)
			}
		}
	}
}
