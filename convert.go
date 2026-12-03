package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"

	"go.yaml.in/yaml/v3"
)

func main() {
	raw, err := os.ReadFile("/in/compose.yaml")
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to read compose file /in/compose.yaml")
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}

	var model map[string]any
	err = yaml.Unmarshal(raw, &model)
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to parse compose file /in/compose.yaml")
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}

	err = Convert(model, "/templates", "/out")
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to apply template")
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
}

func Convert(model map[string]any, templateDir string, out string) error {
	dir, err := os.ReadDir(templateDir)
	if err != nil {
		return fmt.Errorf("cannot access templates dir: %w", err)
	}
	for _, entry := range dir {
		if entry.Name() == "_index.tmpl" {
			continue
		}
		f := filepath.Join(templateDir, entry.Name())
		newOut := filepath.Join(out, entry.Name())
		if entry.IsDir() {
			// Create directory lazily - it will be created when files are written
			err := os.MkdirAll(newOut, fs.ModePerm)
			if err != nil && !os.IsExist(err) {
				return err
			}
			if err := Convert(model, f, newOut); err != nil {
				return err
			}
			// Clean up empty directories
			if isEmpty, _ := isDirEmpty(newOut); isEmpty {
				os.Remove(newOut)
			}
			continue
		}
		err := applyTemplate(model, f, out)
		if err != nil {
			return err
		}
	}
	index := filepath.Join(templateDir, "_index.tmpl")
	if _, err := os.Stat(index); err == nil {
		files, err := os.ReadDir(out)
		if err != nil {
			return err
		}
		err = applyTemplate(files, index, out)
		if err != nil {
			return err
		}
	}
	return nil
}

func isDirEmpty(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

func applyTemplate(model any, file string, output string) error {
	tmpl, err := template.New(filepath.Base(file)).Funcs(helpers).ParseFiles(file)
	if err != nil {
		return fmt.Errorf("cannot parse template %s: %w", file, err)
	}

	buff := bytes.Buffer{}
	err = tmpl.Execute(&buff, model)
	if err != nil {
		return fmt.Errorf("cannot execute template %s: %w", file, err)
	}

	decoder := yaml.NewDecoder(&buff)
	for {
		var doc yaml.Node
		err := decoder.Decode(&doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to parse generated yaml %s: %w", file, err)
		}

		out := bytes.Buffer{}
		encoder := yaml.NewEncoder(&out)
		err = encoder.Encode(&doc)
		if err != nil {
			return fmt.Errorf("failed to encode generated yaml %s: %w", file, err)
		}
		cleanOut := helmActions(out.String())

		fileOut := fileComment(&doc)
		if fileOut != "" {
			if err := writeGenerated(output, fileOut, cleanOut); err != nil {
				return err
			}
			fmt.Printf("Kubernetes resource \033[32;1m%s\033[0;m created\n", fileOut)
		} else {
			fmt.Println(cleanOut)
		}
	}
	return nil
}

// writeGenerated writes a generated file. name comes from a `#!` comment, so it
// must be a plain relative path under dir. os.Root enforces it at the syscall
// level: `..` and symlinks (existing in dir) cannot lead outside of dir.
func writeGenerated(dir, name, content string) error {
	if !filepath.IsLocal(name) {
		return fmt.Errorf("refusing to write %q: generated files must be relative paths under the output directory", name)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o700)
	if err != nil {
		return fmt.Errorf("cannot write generated file %q: %w", name, err)
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return fmt.Errorf("cannot write generated file %q: %w", name, err)
	}
	return f.Close()
}

// nonce makes the internal markers below unforgeable: it is random for each run
// of the transformer, so no value of the Compose model can contain them.
var nonce = rand.Text()

// helmOpen and helmClose are the internal markers helmValue puts around Helm
// actions, so they can become `{{` and `}}` once the YAML is encoded (they would
// be quoted by the encoder otherwise).
var (
	helmOpen  = "HELMOPEN" + nonce
	helmClose = "HELMCLOSE" + nonce
)

var helmMarkers = strings.NewReplacer(helmOpen, "{{", helmClose, "}}")

// helmArgument limits what a model string may look like when helmValue splices
// it in an expression (e.g. a service name in `.Values.<service>.image`).
var helmArgument = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// helmActions turns the helmValue markers of an encoded document into Helm
// actions. Helm evaluates any `{{` of a chart template, so in such a document
// the remaining `{{` can only come from the model and are escaped.
func helmActions(doc string) string {
	if !strings.Contains(doc, helmOpen) {
		return doc
	}
	doc = strings.ReplaceAll(doc, "{{", `{{ "{{" }}`)
	return helmMarkers.Replace(doc)
}

func fileComment(node *yaml.Node) string {
	if node.HeadComment == "" {
		if len(node.Content) > 0 {
			return fileComment(node.Content[0])
		}
		return ""
	}
	for _, s := range strings.Split(node.HeadComment, "\n") {
		s := strings.TrimSpace(s)
		if strings.HasPrefix(s, "#! ") {
			return s[3:]
		}
	}
	return ""
}

var helpers = map[string]any{
	"helmValue": func(s string, args ...any) (string, error) {
		for _, a := range args {
			if v, ok := a.(string); ok && !helmArgument.MatchString(v) {
				return "", fmt.Errorf("%q cannot be used inside a Helm expression", v)
			}
		}
		return fmt.Sprintf("%s %s %s", helmOpen, fmt.Sprintf(s, args...), helmClose), nil
	},
	"isString": func(v any) bool {
		_, ok := v.(string)
		return ok
	},
	"hasAttribute": func(m any, attribute string) bool {
		if m == nil {
			return false
		}
		mapValue, ok := m.(map[string]any)
		if !ok {
			return false
		}
		_, exists := mapValue[attribute]
		return exists
	},
	"getAttribute": func(m any, attribute string) any {
		if m == nil {
			return nil
		}
		mapValue, ok := m.(map[string]any)
		if !ok {
			return nil
		}
		return mapValue[attribute]
	},
	"required": func(attr string, a any) any {
		if a != nil {
			return a
		}
		ExitError("missing required attribute in compose model", errors.New(attr))
		return nil
	},
	"seconds": func(s any) float64 {
		duration, _ := time.ParseDuration(s.(string))
		return duration.Seconds()
	},
	"uppercase": func(s string) string {
		return strings.ToUpper(s)
	},
	"title": func(s string) string {
		return strings.Title(s)
	},
	"safe": func(s string) string {
		return safe(s)
	},
	"truncate": func(n int, s []any) []any {
		return s[n:]
	},
	"join": func(sep string, s []any) string {
		var ss []string
		for _, a := range s {
			ss = append(ss, a.(string))
		}
		return strings.Join(ss, sep)
	},
	"base64": func(s string) string {
		return base64.StdEncoding.EncodeToString([]byte(s))
	},
	"readfile": func(s string) string {
		file, err := os.ReadFile(s)
		if err != nil {
			ExitError("failed to read "+s, err)
		}
		return string(file)
	},
	"getenv": func(s string) string {
		return os.Getenv(s)
	},
	"dir": func(s string) string {
		return filepath.Dir(s)
	},
	"indent": func(s string, indent int) string {
		indentation := strings.Repeat(" ", indent)
		lines := strings.Builder{}
		sc := bufio.NewScanner(strings.NewReader(s))
		for sc.Scan() {
			lines.WriteString(indentation)
			lines.WriteString(sc.Text())
			lines.WriteString("\n")
		}
		return lines.String()
	},
	"map": func(s string, rules ...string) string {
		for _, rule := range rules {
			before, after, _ := strings.Cut(rule, "->")
			if s == strings.TrimSpace(before) {
				return strings.TrimSpace(after)
			}
		}
		return s
	},
	"portName": func(service string, port any) string {
		var portAsString string
		switch port.(type) {
		case string:
			portAsString = port.(string)
			break
		case int:
			portAsString = strconv.Itoa(port.(int))
			break
		}
		shrinkTo := 15 - (len(portAsString) + 1)
		if len(service) < shrinkTo {
			shrinkTo = len(service)
		}
		return safe(fmt.Sprintf("%s-%s", service[0:shrinkTo], portAsString))
	},
}

func safe(s string) string {
	s = strings.ToLower(s)
	s = strings.Map(func(r rune) rune {
		if ('a' <= r && r <= 'z') ||
			('A' <= r && r <= 'Z') ||
			('0' <= r && r <= '9') {
			return r
		}
		return '-'
	}, s)
	for len(s) > 0 && s[0] == '-' {
		s = s[1:]
	}
	return s
}

func ExitError(message string, err error) {
	fmt.Fprintf(os.Stderr, "%s: %s\n", message, err)
	os.Exit(1)
}
