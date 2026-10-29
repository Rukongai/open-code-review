// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package agent

import (
	"strings"
	"testing"

	"github.com/alibaba/open-code-review/internal/config/rules"
	"github.com/alibaba/open-code-review/internal/model"
	"github.com/alibaba/open-code-review/internal/session"
)

func TestWhyExcluded_ReportsRule(t *testing.T) {
	tests := []struct {
		name       string
		filter     *rules.FileFilter
		diff       model.Diff
		wantReason ExcludeReason
		wantRule   string
	}{
		{"user exclude keeps the pattern as written", &rules.FileFilter{Exclude: []string{"Docs/**"}}, model.Diff{NewPath: "docs/a.go"}, ExcludeUserRule, "Docs/**"},
		{"default path", nil, model.Diff{NewPath: "pkg/foo_test.go"}, ExcludeDefaultPath, "**/*_test.go"},
		{"extension", nil, model.Diff{NewPath: "notes.txt"}, ExcludeExtension, ".txt"},
		{"dotenv", nil, model.Diff{NewPath: "app/.env.prod"}, ExcludeSecret, ".env*"},
		{"secret on the old path of a rename", nil, model.Diff{OldPath: ".env", NewPath: "config.go"}, ExcludeSecret, ".env*"},
		{"binary has no rule", nil, model.Diff{NewPath: "logo.png", IsBinary: true}, ExcludeBinary, ""},
		{"selected", nil, model.Diff{NewPath: "main.go"}, ExcludeNone, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, rule := New(Args{FileFilter: tt.filter}).whyExcluded(tt.diff)
			if reason != tt.wantReason || rule != tt.wantRule {
				t.Errorf("whyExcluded = (%q, %q), want (%q, %q)", reason, rule, tt.wantReason, tt.wantRule)
			}
		})
	}
}

func TestManifestExcludedCarriesRule(t *testing.T) {
	a := newManifestFlowAgent(t, nil, nil)
	a.args.Template.MaxTokens = 100
	decisions := a.selectFiles([]model.Diff{
		{OldPath: "main.go", NewPath: "main.go", Diff: "+x"},
		{OldPath: "notes.txt", NewPath: "notes.txt", Diff: "+x"},
		{OldPath: "gone.go", NewPath: "gone.go", IsDeleted: true},
		{OldPath: "huge.go", NewPath: "huge.go", Diff: "+" + strings.Repeat("x", 4000)},
	})
	if err := a.registerExclusions(decisions); err != nil {
		t.Fatalf("registerExclusions: %v", err)
	}
	got := map[string]session.ExcludedItem{}
	for _, item := range finishManifestFlow(t, a).Coverage.Excluded {
		got[item.Path] = item
	}
	if len(got) != 3 {
		t.Fatalf("excluded = %+v, want notes.txt, gone.go and huge.go", got)
	}
	if item := got["notes.txt"]; item.ExcludeReason != ExcludeExtension || item.Rule != ".txt" {
		t.Errorf("notes.txt = %+v", item)
	}
	if item := got["gone.go"]; item.ExcludeReason != ExcludeDeleted || item.Rule != "" {
		t.Errorf("gone.go = %+v", item)
	}
	if item := got["huge.go"]; item.ExcludeReason != ExcludeTooLarge || !strings.Contains(item.Rule, "exceeds limit") {
		t.Errorf("huge.go = %+v", item)
	}
}
