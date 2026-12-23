package config

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// TestConfigurationIsDocumented makes sure that docs/configuration.md lists
// every key in the section it belongs to, and no others.
func TestConfigurationIsDocumented(t *testing.T) {
	b, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	rowRe := regexp.MustCompile("^\\| `([a-z_]+)` \\|")
	headingRe := regexp.MustCompile("^##+ `(\\[+[a-z.]+\\]+)`$")
	docs := map[string]map[string]bool{} // section -> keys
	section := ""
	for _, line := range strings.Split(string(b), "\n") {
		if m := headingRe.FindStringSubmatch(line); m != nil {
			section = m[1]
			docs[section] = map[string]bool{}
		} else if strings.HasPrefix(line, "## ") {
			section = ""
		} else if m := rowRe.FindStringSubmatch(line); m != nil {
			if section == "" {
				t.Errorf("key %s is listed outside a section", m[1])
				continue
			}
			docs[section][m[1]] = true
		}
	}

	for section, typ := range map[string]reflect.Type{
		"[github]":     reflect.TypeFor[GitHub](),
		"[host]":       reflect.TypeFor[Host](),
		"[[pool]]":     reflect.TypeFor[Pool](),
		"[[pool.dir]]": reflect.TypeFor[Dir](),
		"[recipes]":    reflect.TypeFor[Recipes](),
	} {
		known := map[string]bool{}
		for i := range typ.NumField() {
			key := typ.Field(i).Tag.Get("toml")
			known[key] = true
			if section == "[[pool]]" && key == "dir" {
				continue // has a section of its own
			}
			if !docs[section][key] {
				t.Errorf("%s: key %s is not in docs/configuration.md", section, key)
			}
		}
		for key := range docs[section] {
			if !known[key] {
				t.Errorf("%s: docs/configuration.md lists %s, which does not exist", section, key)
			}
		}
	}
}

// TestDocumentedConfigParses tries the complete configuration that
// docs/getting-started.md tells people to write.
func TestDocumentedConfigParses(t *testing.T) {
	b, err := os.ReadFile("../../docs/getting-started.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(b), "```toml\n")
	example, _, ok := strings.Cut(rest, "```")
	if !ok {
		t.Fatal("no TOML example found")
	}
	if _, err := Parse([]byte(example)); err != nil {
		t.Error(err)
	}
}
