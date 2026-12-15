// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/alibaba/open-code-review/internal/config/template"
	"github.com/alibaba/open-code-review/internal/llm"
	"github.com/alibaba/open-code-review/internal/model"
	"github.com/alibaba/open-code-review/internal/session"
	"github.com/alibaba/open-code-review/internal/stdout"
	"github.com/alibaba/open-code-review/internal/telemetry"
)

const maxFilesPerGroup = 10

// smallChangeSetLabel labels the single group a below-threshold change set is
// bundled into. Unlike an LLM-produced label it carries no semantics, because
// no partition was computed: every file simply went in together.
const smallChangeSetLabel = "small change set"

// FileGroup is a set of semantically related diffs to be reviewed in one LLM call.
type FileGroup struct {
	Label string
	Diffs []model.Diff
}

// FileGroupInfo is the exported, JSON-friendly representation of a file group.
type FileGroupInfo struct {
	Label string   `json:"label"`
	Files []string `json:"files"`
}

// groupingResponse is one group as returned by the LLM. Files holds the integer
// indices printed beside each file in buildFileList, not paths: an index costs a
// few output tokens where a path costs its full length, so the response stays
// well inside the completion limit even for large change sets and no longer
// truncates into a whole-set per-file fallback.
type groupingResponse struct {
	Label string `json:"label"`
	Files []int  `json:"files"`
}

// groupDiffsResult holds the grouping output and any LLM usage to record.
type groupDiffsResult struct {
	groups []FileGroup
	usage  *llm.UsageInfo
}

// groupingSessionOpts carries optional session-recording context.
// When non-nil, callGroupingLLM writes an LLM request/response record into the
// session history so the grouping call is visible in retry reports and viewers.
type groupingSessionOpts struct {
	session  *session.SessionHistory
	provider string
	model    string
}

// groupDiffs calls the LLM with file metadata (no diff content) to produce
// semantic groups. Falls back to groupByDirectory when that call fails.
func groupDiffs(ctx context.Context, diffs []model.Diff, client llm.LLMClient, modelName string, tpl template.Template, tokenLimit int, sessOpts *groupingSessionOpts) groupDiffsResult {
	if len(diffs) <= 1 {
		// Nothing to partition, whatever the thresholds say. This short-circuit is
		// unconditional and must stay ahead of GroupingPlan, which returns
		// GroupingViaLLM once GroupingMinFiles is 0 — that would send a grouping
		// call for a single file. Keeping it here also keeps the group's label as
		// the file path rather than smallChangeSetLabel.
		//
		// The skip is still reported: someone counting skipped groupings must not
		// have to know about a hidden path. Telemetry only, though — it is
		// aggregated and has to be complete, whereas a reader of the terminal does
		// not need telling that one file needs no partition.
		if len(diffs) == 1 {
			totalChanged, _ := diffsChurn(diffs)
			emitGroupingSkipped(ctx, template.GroupingPerFile, len(diffs), totalChanged, tpl)
		}
		return groupDiffsResult{groups: toSingleFileGroups(diffs)}
	}

	// A small change set decides its partition without an LLM round trip: too
	// few files for the call to buy any information. Whether they can then share
	// one review is a separate question that churn answers. See
	// Template.GroupingPlan.
	totalChanged, _ := diffsChurn(diffs)
	if strategy := tpl.GroupingPlan(len(diffs), totalChanged); strategy != template.GroupingViaLLM {
		return groupDiffsResult{groups: groupWithoutLLM(ctx, diffs, strategy, tpl, totalChanged, tokenLimit)}
	}

	if tpl.GroupingTask == nil || len(tpl.GroupingTask.Messages) == 0 {
		return groupDiffsResult{groups: toSingleFileGroups(diffs)}
	}

	groups, usage, err := callGroupingLLM(ctx, diffs, client, modelName, tpl.GroupingTask, tpl.CompletionTokenLimit(), sessOpts)
	if err != nil {
		groups = groupByDirectory(diffs, tokenLimit)
		fmt.Fprintf(stdout.Writer(), "[ocr] LLM grouping failed (%v), falling back to directory grouping: %d file(s) in %d group(s)\n",
			err, len(diffs), len(groups))
		// Its own event rather than grouping.skipped: the call was attempted, so
		// the thresholds that explain a skip say nothing here, and the error does.
		telemetry.Event(ctx, "grouping.fallback",
			telemetry.AnyToAttr("strategy", template.GroupingByDirectory.String()),
			telemetry.AnyToAttr("file.count", len(diffs)),
			telemetry.AnyToAttr("group.count", len(groups)),
			telemetry.AnyToAttr("error", err.Error()))
		return groupDiffsResult{groups: groups, usage: usage}
	}

	groups = enforceGroupTokenBudget(groups, tokenLimit)
	return groupDiffsResult{groups: groups, usage: usage}
}

// groupWithoutLLM partitions a below-threshold change set locally, in the shape
// GroupingPlan chose. Both shapes report the file count and churn that drove
// the decision but not the thresholds, which ride on the telemetry event
// instead: a threshold of 0 disables its step, and there is then no meaningful
// comparison for the log line to claim.
func groupWithoutLLM(ctx context.Context, diffs []model.Diff, strategy template.GroupingStrategy, tpl template.Template, totalChanged int64, tokenLimit int) []FileGroup {
	groups := toSingleFileGroups(diffs)
	if strategy == template.GroupingBundleAll {
		// enforceMaxFilesPerGroup guards a GroupingMinFiles raised past
		// maxFilesPerGroup. enforceGroupTokenBudget is the prompt-size valve: a
		// bundle that outgrows the limit degrades to per-file groups, the same
		// shape GroupingPerFile produces.
		//
		// A known cost of bundling: the --max-tokens-budget look-ahead in
		// dispatchSubtasks is per group, so a bundle makes it all-or-nothing over
		// the whole change set — a rejected bundle covers no file at all, where
		// per-file groups would have covered as many as the budget allowed. It
		// also over-charges the bundle: that estimate sums estimateDiffFileTokens,
		// which pays the fixed prompt overhead once per file, while a bundle's
		// files share one conversation.
		groups = enforceMaxFilesPerGroup([]FileGroup{{Label: smallChangeSetLabel, Diffs: diffs}})
		groups = enforceGroupTokenBudget(groups, tokenLimit)
	}

	// The log describes the partition that came out, not the one GroupingPlan
	// asked for: a bundle that trips a size valve above ends up as several
	// groups, and a line still claiming "one group" would misdirect anyone
	// tracing why more than one review call appeared. Telemetry keeps reporting
	// the decision, since that is what the thresholds beside it explain.
	var shape string
	switch {
	case len(groups) == 1:
		shape = "reviewing as one group"
	case len(groups) == len(diffs):
		shape = "reviewing per file"
	default:
		shape = fmt.Sprintf("reviewing as %d groups", len(groups))
	}
	fmt.Fprintf(stdout.Writer(), "[ocr] Skipping LLM grouping for %d file(s), %d changed line(s) — %s\n",
		len(diffs), totalChanged, shape)
	emitGroupingSkipped(ctx, strategy, len(diffs), totalChanged, tpl)

	return groups
}

// emitGroupingSkipped records a partition that was decided without an LLM round
// trip. Both skip paths report through here so their attribute sets cannot drift
// apart.
//
// The count rides on file.count, not group.file_count: the event fires before any
// FileGroup exists, so it describes the change set the way review.started does,
// rather than the group-scoped spans that pair group.file_count with a
// group.label there is none of here.
func emitGroupingSkipped(ctx context.Context, strategy template.GroupingStrategy, fileCount int, totalChanged int64, tpl template.Template) {
	telemetry.Event(ctx, "grouping.skipped",
		telemetry.AnyToAttr("strategy", strategy.String()),
		telemetry.AnyToAttr("file.count", fileCount),
		telemetry.AnyToAttr("lines.changed", totalChanged),
		telemetry.AnyToAttr("threshold.files", tpl.GroupingMinFiles),
		telemetry.AnyToAttr("threshold.lines", tpl.GroupingBundleLineThreshold))
}

func callGroupingLLM(ctx context.Context, diffs []model.Diff, client llm.LLMClient, modelName string, task *template.LlmConversation, maxTokens int, sessOpts *groupingSessionOpts) (groups []FileGroup, usage *llm.UsageInfo, err error) {
	var rec *session.TaskRecord
	startTime := time.Now()
	defer func() {
		if r := recover(); r != nil {
			groups = nil
			err = fmt.Errorf("grouping LLM panicked: %v", r)
			if rec != nil {
				rec.Response = nil
				rec.SetError(err, time.Since(startTime))
			}
		}
	}()

	fileList := buildFileList(diffs)

	messages := make([]llm.Message, 0, len(task.Messages))
	for _, m := range task.Messages {
		content := strings.ReplaceAll(m.Content, "{{file_list}}", fileList)
		messages = append(messages, llm.NewTextMessage(m.Role, content))
	}

	const groupingFileKey = "__grouping__"

	if sessOpts != nil && sessOpts.session != nil {
		fs := sessOpts.session.GetOrCreateFileSession(groupingFileKey)
		rec = fs.AppendTaskRecord(session.GroupingTask, messages)
		ctx = llm.ContextWithSessionKey(ctx,
			llm.SessionTaskKey(sessOpts.session.SessionID, string(session.GroupingTask), groupingFileKey))
		ctx = llm.WithRequestMeta(ctx, llm.RequestMeta{
			Provider:  sessOpts.provider,
			Model:     sessOpts.model,
			FilePath:  groupingFileKey,
			TaskType:  string(session.GroupingTask),
			RequestNo: rec.RequestNo,
		})
	}

	if maxTokens <= 0 {
		maxTokens = 4096
	}

	resp, err := client.CompletionsWithCtx(ctx, llm.ChatRequest{
		Model:     modelName,
		Messages:  messages,
		MaxTokens: maxTokens,
	})
	duration := time.Since(startTime)

	if err != nil {
		if rec != nil {
			rec.SetError(err, duration)
		}
		return nil, nil, fmt.Errorf("grouping LLM call: %w", err)
	}

	usage = resp.Usage

	content := resp.Content()
	if content == "" {
		if rec != nil {
			rec.SetError(fmt.Errorf("grouping LLM returned empty response"), duration)
		}
		return nil, usage, fmt.Errorf("grouping LLM returned empty response")
	}

	groups, err = parseGroupingResponse(content, diffs)
	if rec != nil {
		if err != nil {
			rec.SetError(fmt.Errorf("grouping response parse failed: %w", err), duration)
		} else {
			rec.SetResponse(resp, duration)
		}
	}
	return groups, usage, err
}

// buildFileList renders the change set for the grouping prompt, one file per
// line, each prefixed with its zero-based index. The index is what the model
// groups by (see groupingResponse): it maps back to diffs[i] in
// parseGroupingResponse, so the two must agree on ordering — both walk diffs in
// slice order. formatDiffEntry is left untouched because it is shared with the
// other-changed-files block, which has no index to show.
func buildFileList(diffs []model.Diff) string {
	var sb strings.Builder
	for i, d := range diffs {
		fmt.Fprintf(&sb, "[%d] %s\n", i, formatDiffEntry(d))
	}
	return sb.String()
}

func parseGroupingResponse(content string, diffs []model.Diff) ([]FileGroup, error) {
	resp, err := decodeGroupingArray(content)
	if err != nil {
		// A parse failure (including a response truncated by the completion limit)
		// returns an error; the caller falls back to groupByDirectory. Indices
		// keep this output an order of magnitude smaller than paths did, so a
		// truncation that reaches this point is far rarer than before.
		return nil, fmt.Errorf("parse grouping JSON: %w", err)
	}

	seen := make([]bool, len(diffs))
	var groups []FileGroup

	for _, g := range resp {
		var gDiffs []model.Diff
		for _, idx := range g.Files {
			if idx < 0 || idx >= len(diffs) {
				// Skip an index that names no file — the index equivalent of the
				// unknown-path case the path-based version skipped.
				continue
			}
			if seen[idx] {
				// Skip duplicate — file already assigned to an earlier group.
				continue
			}
			seen[idx] = true
			gDiffs = append(gDiffs, diffs[idx])
		}
		if len(gDiffs) > 0 {
			groups = append(groups, FileGroup{Label: g.Label, Diffs: gDiffs})
		}
	}

	// Files not covered by any group get their own single-file group
	for i, d := range diffs {
		if !seen[i] {
			groups = append(groups, FileGroup{Label: d.NewPath, Diffs: []model.Diff{d}})
		}
	}

	// Enforce max files per group
	groups = enforceMaxFilesPerGroup(groups)

	return groups, nil
}

// decodeGroupingArray returns the first JSON value in content, which must be
// the grouping array, and ignores the text around it. Models wrap the array
// despite the prompt: a sentence before it, a ```json fence (whose closing line
// need not be the last one), a note after it. Each '[' or '{' is tried in turn
// until one starts a complete value. That value is the answer: an object is an
// error, since the prompt allows no wrapper, and an array that is not a list of
// groups is skipped whole, so none of its inner arrays is mistaken for one. A
// value cut off at the end (the completion limit) is an error too, rather than
// a reason to try a later '[' that is only an inner array of the truncated one.
func decodeGroupingArray(content string) ([]groupingResponse, error) {
	var firstErr error
	for i := 0; i < len(content); i++ {
		c := content[i]
		if c != '[' && c != '{' {
			continue
		}
		var raw json.RawMessage
		if err := json.NewDecoder(strings.NewReader(content[i:])).Decode(&raw); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, err
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if c == '{' {
			return nil, errors.New("expected a JSON array, got an object")
		}
		var resp []groupingResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			i += len(raw) - 1
			continue
		}
		return resp, nil
	}
	if firstErr == nil {
		firstErr = errors.New("no JSON array in response")
	}
	return nil, firstErr
}

// groupByDirectory partitions a change set without an LLM, for when the
// grouping call failed. One file per group would review each file without its
// neighbours, so files in the same directory go together, and a test whose
// implementation is the only same-stem file elsewhere in the change set joins
// that implementation's directory. A directory over maxFilesPerGroup or
// tokenLimit (the bounds the LLM path enforces) is split between stems, so
// foo.ts and foo.test.ts stay in one group wherever they fit. Groups keep the
// order of the files that open them, so the output depends only on diffs.
func groupByDirectory(diffs []model.Diff, tokenLimit int) []FileGroup {
	type dirGroup struct {
		dir    string
		units  [][]int // indices into diffs, one slice per stem
		byStem map[string]int
	}

	stems := make([]string, len(diffs))
	isTest := make([]bool, len(diffs))
	// implDir maps a stem to the directory of its non-test files, or to "" when
	// they sit in more than one directory and the pairing is ambiguous.
	implDir := make(map[string]string)
	for i, d := range diffs {
		stems[i], isTest[i] = testStem(d.NewPath)
		if isTest[i] {
			continue
		}
		dir := path.Dir(d.NewPath)
		if prev, ok := implDir[stems[i]]; ok && prev != dir {
			implDir[stems[i]] = ""
		} else {
			implDir[stems[i]] = dir
		}
	}

	var order []*dirGroup
	byDir := make(map[string]*dirGroup)
	for i, d := range diffs {
		dir := path.Dir(d.NewPath)
		if impl := implDir[stems[i]]; isTest[i] && impl != "" {
			dir = impl
		}
		g := byDir[dir]
		if g == nil {
			g = &dirGroup{dir: dir, byStem: make(map[string]int)}
			byDir[dir] = g
			order = append(order, g)
		}
		u, ok := g.byStem[stems[i]]
		if !ok {
			u = len(g.units)
			g.byStem[stems[i]] = u
			g.units = append(g.units, nil)
		}
		g.units[u] = append(g.units[u], i)
	}

	tokens := make([]int64, len(diffs))
	if tokenLimit > 0 {
		for i, d := range diffs {
			tokens[i] = int64(llm.CountTokens(d.Diff))
		}
	}
	fits := func(files int, toks int64) bool {
		return files <= maxFilesPerGroup && (tokenLimit <= 0 || toks <= int64(tokenLimit))
	}

	groups := make([]FileGroup, 0, len(order))
	for _, g := range order {
		label := g.dir
		if label == "." {
			label = "(repository root)"
		}
		var cur []model.Diff
		var curTokens int64
		flush := func() {
			if len(cur) > 0 {
				groups = append(groups, FileGroup{Label: label, Diffs: cur})
				cur, curTokens = nil, 0
			}
		}
		for _, unit := range g.units {
			var unitTokens int64
			for _, i := range unit {
				unitTokens += tokens[i]
			}
			if !fits(len(cur)+len(unit), curTokens+unitTokens) {
				flush()
			}
			if fits(len(cur)+len(unit), curTokens+unitTokens) {
				for _, i := range unit {
					cur = append(cur, diffs[i])
				}
				curTokens += unitTokens
				continue
			}
			// The stem alone outgrows a group: split it file by file. A file
			// over the token limit on its own still gets a group of its own.
			for _, i := range unit {
				if !fits(len(cur)+1, curTokens+tokens[i]) {
					flush()
				}
				cur = append(cur, diffs[i])
				curTokens += tokens[i]
			}
		}
		flush()
	}
	return groups
}

// testMarkers are the name suffixes that mark a test file; "Tests" precedes
// "Test" so FooTests reduces to Foo rather than FooS.
var testMarkers = []string{".test", ".spec", "_test", "_spec", "Tests", "Test"}

// testStem returns the name a file pairs by and whether it is a test:
// foo.test.ts, foo.spec.ts, foo_test.go, test_foo.py, FooTest.java and
// FooTests.cs all pair with foo / Foo. The extension is dropped, so foo.tsx
// pairs with foo.test.ts as well.
func testStem(p string) (string, bool) {
	base := path.Base(p)
	name := strings.TrimSuffix(base, path.Ext(base))
	if name == "" {
		return base, false
	}
	for _, marker := range testMarkers {
		if stem, ok := strings.CutSuffix(name, marker); ok && stem != "" {
			return stem, true
		}
	}
	if stem, ok := strings.CutPrefix(name, "test_"); ok && stem != "" {
		return stem, true
	}
	return name, false
}

// enforceMaxFilesPerGroup splits groups that exceed maxFilesPerGroup into smaller chunks.
func enforceMaxFilesPerGroup(groups []FileGroup) []FileGroup {
	var result []FileGroup
	for _, g := range groups {
		if len(g.Diffs) <= maxFilesPerGroup {
			result = append(result, g)
			continue
		}
		for i := 0; i < len(g.Diffs); i += maxFilesPerGroup {
			end := min(i+maxFilesPerGroup, len(g.Diffs))
			result = append(result, FileGroup{
				Label: g.Label,
				Diffs: g.Diffs[i:end],
			})
		}
	}
	return result
}

// enforceGroupTokenBudget splits groups whose combined diffs exceed the token limit.
func enforceGroupTokenBudget(groups []FileGroup, tokenLimit int) []FileGroup {
	if tokenLimit <= 0 {
		return groups
	}
	var result []FileGroup
	for _, g := range groups {
		total := int64(0)
		for _, d := range g.Diffs {
			total += int64(llm.CountTokens(d.Diff))
		}
		if total <= int64(tokenLimit) {
			result = append(result, g)
		} else {
			for _, d := range g.Diffs {
				result = append(result, FileGroup{
					Label: g.Label + " (split: " + d.NewPath + ")",
					Diffs: []model.Diff{d},
				})
			}
		}
	}
	return result
}

// fileGroupKey returns a deterministic key for a file group: sorted paths joined by comma.
func fileGroupKey(diffs []model.Diff) string {
	if len(diffs) == 1 {
		return diffs[0].NewPath
	}
	paths := make([]string, len(diffs))
	for i, d := range diffs {
		paths[i] = d.NewPath
	}
	sort.Strings(paths)
	return strings.Join(paths, ",")
}

func toSingleFileGroups(diffs []model.Diff) []FileGroup {
	groups := make([]FileGroup, 0, len(diffs))
	for _, d := range diffs {
		groups = append(groups, FileGroup{
			Label: d.NewPath,
			Diffs: []model.Diff{d},
		})
	}
	return groups
}
