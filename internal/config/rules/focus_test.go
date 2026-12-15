// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package rules

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const focusSuffix = "\n\n---\n\n## Additional Review Focus (Mandatory)\n\n"

// newFocusResolver builds a resolver whose custom, project and global layers
// each own one path; every other path falls through to the system layer.
func newFocusResolver(t *testing.T, focus string) *composedResolver {
	t.Helper()
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	writeJSON := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON(filepath.Join(home, "rule.json"), `{"rules":[{"path":"global.go","rule":"global rule"}]}`)
	repo := t.TempDir()
	writeJSON(filepath.Join(repo, ".opencodereview", "rule.json"), `{"rules":[{"path":"project.go","rule":"project rule"},{"path":"merged.go","rule":"merged rule","merge_system_rule":true}]}`)
	custom := filepath.Join(t.TempDir(), "custom.json")
	writeJSON(custom, `{"rules":[{"path":"custom.go","rule":"custom rule"},{"path":"blank.go","rule":""}]}`)

	resolver, _, err := NewResolver(repo, custom, ResolverOptions{Focus: focus})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	return resolver.(*composedResolver)
}

func TestFocusAppendsToEveryLayer(t *testing.T) {
	const focus = "Concurrency:\nlook for races."
	plain := newFocusResolver(t, "")
	focused := newFocusResolver(t, focus)
	for _, path := range []string{"custom.go", "project.go", "merged.go", "global.go", "system.go", "blank.go"} {
		base := plain.Resolve(path)
		if base == "" {
			t.Fatalf("%s: base rule is empty", path)
		}
		want := base + focusSuffix + focus
		if got := focused.Resolve(path); got != want {
			t.Errorf("Resolve(%s) = %q, want %q", path, got, want)
		}
		detail, baseDetail := focused.ResolveDetail(path), plain.ResolveDetail(path)
		if detail.Rule != want || detail.Source != baseDetail.Source || detail.Pattern != baseDetail.Pattern {
			t.Errorf("ResolveDetail(%s) = %+v, want rule %q from %s %q", path, detail, want, baseDetail.Source, baseDetail.Pattern)
		}
	}
	// An entry with an empty rule and no merge_system_rule is still skipped:
	// the path falls through to the system rule rather than matching the entry.
	if got := plain.ResolveDetail("blank.go").Source; got != "system" {
		t.Errorf("blank.go resolved from %q, want the system layer", got)
	}
}

func TestFocusLeavesEmptyRulesEmpty(t *testing.T) {
	c := &composedResolver{
		custom: &ProjectRule{Rules: []ProjectRuleEntry{{Path: "a.go", Rule: ""}}},
		system: &sniffer{inner: &SystemRule{}},
		focus:  "security",
	}
	if got := c.Resolve("a.go"); got != "" {
		t.Errorf("Resolve = %q, want empty", got)
	}
	if got := c.ResolveDetail("a.go").Rule; got != "" {
		t.Errorf("ResolveDetail rule = %q, want empty", got)
	}
}

func TestFocusChangesCanonicalConfig(t *testing.T) {
	plain := newFocusResolver(t, "").CanonicalConfig()
	a := newFocusResolver(t, "security").CanonicalConfig()
	b := newFocusResolver(t, "performance").CanonicalConfig()
	if slices.Equal(plain, a) || slices.Equal(a, b) {
		t.Errorf("focus must change the rule config: plain=%v a=%v b=%v", plain, a, b)
	}
	if !slices.Equal(newFocusResolver(t, "security").CanonicalConfig(), a) {
		t.Error("the same focus must give the same rule config")
	}
}
