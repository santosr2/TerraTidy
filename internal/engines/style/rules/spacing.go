package rules

import (
	"os"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/santosr2/TerraTidy/pkg/sdk"
)

// NoLeadingTrailingBlankLinesRule ensures no leading/trailing blank lines inside blocks.
// Internal blank lines are allowed for readability.
type NoLeadingTrailingBlankLinesRule struct{}

// Name returns the rule identifier.
func (r *NoLeadingTrailingBlankLinesRule) Name() string {
	return "style.no-leading-trailing-blank-lines"
}

// Description returns a human-readable description of the rule.
func (r *NoLeadingTrailingBlankLinesRule) Description() string {
	return "Ensures there are no leading or trailing blank lines inside blocks"
}

// Check examines the file for leading/trailing blank lines inside blocks.
func (r *NoLeadingTrailingBlankLinesRule) Check(ctx *sdk.Context, file *hcl.File) ([]sdk.Finding, error) {
	var findings []sdk.Finding

	hclFile, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return findings, nil
	}

	content, err := os.ReadFile(ctx.File)
	if err != nil {
		return nil, err
	}
	lines := splitLines(content)
	comments := multiLineComments(content)

	// Check each block for leading/trailing blank lines
	for _, block := range hclFile.Blocks {
		blockFindings := r.checkBlock(ctx, block, lines, comments)
		findings = append(findings, blockFindings...)
	}

	return findings, nil
}

func (r *NoLeadingTrailingBlankLinesRule) checkBlock(ctx *sdk.Context, block *hclsyntax.Block, lines []string, comments map[int]int) []sdk.Finding {
	var findings []sdk.Finding

	leading, trailing := edgeBlankLines(block, lines, comments)
	report := func(lineNum int, message string) {
		findings = append(findings, sdk.Finding{
			Rule:    r.Name(),
			Message: message,
			File:    ctx.File,
			Location: sdk.Location{
				Filename:    ctx.File,
				StartLine:   lineNum,
				StartColumn: 1,
				EndLine:     lineNum,
				EndColumn:   1,
			},
			Severity: sdk.SeverityInfo,
		})
	}
	for _, lineNum := range leading {
		report(lineNum, "Leading blank line inside block")
	}
	for _, lineNum := range trailing {
		report(lineNum, "Trailing blank line inside block")
	}

	// Also check nested blocks recursively
	for _, nested := range block.Body.Blocks {
		nestedFindings := r.checkBlock(ctx, nested, lines, comments)
		findings = append(findings, nestedFindings...)
	}

	return findings
}

// Fix removes leading/trailing blank lines inside blocks.
func (r *NoLeadingTrailingBlankLinesRule) Fix(ctx *sdk.Context, _ *hcl.File) (*sdk.FixResult, error) {
	content, err := os.ReadFile(ctx.File)
	if err != nil {
		return nil, err
	}
	return WholeFileEdit(content, formatAndCleanBlankLines(content)), nil
}

// BlankLineBetweenBlocksRule ensures blank lines between top-level blocks.
type BlankLineBetweenBlocksRule struct{}

// Name returns the rule identifier.
func (r *BlankLineBetweenBlocksRule) Name() string {
	return "style.blank-line-between-blocks"
}

// Description returns a human-readable description of the rule.
func (r *BlankLineBetweenBlocksRule) Description() string {
	return "Ensures there is exactly one blank line between top-level blocks"
}

// getBlankLineConfig extracts min_lines and max_lines from config. Negative
// values have no meaning and leave the default in place.
func (r *BlankLineBetweenBlocksRule) getBlankLineConfig(config map[string]any) (minLines, maxLines int) {
	minLines = 1 // Default: at least 1 blank line
	maxLines = 1 // Default: at most 1 blank line

	if config == nil {
		return minLines, maxLines
	}

	options, ok := config["options"].(map[string]any)
	if !ok {
		return minLines, maxLines
	}

	if v, ok := lineCountOption(options["min_lines"]); ok {
		minLines = v
	}
	if v, ok := lineCountOption(options["max_lines"]); ok {
		maxLines = v
	}

	// Ensure min <= max
	if minLines > maxLines {
		minLines = maxLines
	}

	return minLines, maxLines
}

// maxLineCountOption caps line counts from the config. Far above any real layout,
// it keeps a huge value, as in "no limit", from overflowing line arithmetic.
const maxLineCountOption = 1000

// lineCountOption reads a number of lines from a config value.
func lineCountOption(value any) (int, bool) {
	count := -1.0
	switch v := value.(type) {
	case int:
		count = float64(v)
	case float64:
		count = v
	}
	return int(min(count, maxLineCountOption)), count >= 0
}

// blockGap is a gap between two top-level blocks with the wrong number of blank
// lines. Check and Fix both work from it, so they cannot disagree.
type blockGap struct {
	next    *hclsyntax.Block
	after   int   // line after which the missing blank lines belong
	missing int   // number of blank lines to add
	excess  []int // blank lines to remove
}

// findBadGaps returns the gaps with fewer than minLines blank lines in total, or
// with a run of more than maxLines. One more is accepted in a gap that holds a
// comment, because two blank lines above a comment commonly divide sections.
func findBadGaps(body *hclsyntax.Body, content []byte, minLines, maxLines int) []blockGap {
	lines := splitLines(content)
	comments := multiLineComments(content)

	var gaps []blockGap
	for i := 0; i < len(body.Blocks)-1; i++ {
		gap := blockGap{next: body.Blocks[i+1], after: body.Blocks[i].Range().End.Line}
		for comments[gap.after] > 0 {
			gap.after = comments[gap.after]
		}

		startLine := gap.next.Range().Start.Line
		accepted := maxLines
		if hasCommentBetween(lines, gap.after, startLine) {
			accepted++
		}

		blankLines := 0
		for _, run := range blankRunsBetween(lines, gap.after, startLine, body.Attributes, comments) {
			length := run.end - run.start + 1
			blankLines += length
			if length <= accepted {
				continue
			}
			for lineNum := run.start + maxLines; lineNum <= run.end; lineNum++ {
				gap.excess = append(gap.excess, lineNum)
			}
		}
		gap.missing = max(0, minLines-blankLines)

		if gap.missing > 0 || len(gap.excess) > 0 {
			gaps = append(gaps, gap)
		}
	}
	return gaps
}

// Check examines the file for blank line violations between blocks.
func (r *BlankLineBetweenBlocksRule) Check(ctx *sdk.Context, file *hcl.File) ([]sdk.Finding, error) {
	var findings []sdk.Finding

	hclFile, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return findings, nil
	}

	content, err := os.ReadFile(ctx.File)
	if err != nil {
		return nil, err
	}

	minLines, maxLines := r.getBlankLineConfig(ctx.Options)
	for _, gap := range findBadGaps(hclFile, content, minLines, maxLines) {
		message := "Missing blank line between blocks"
		if gap.missing == 0 {
			message = "Too many blank lines between blocks (should be exactly 1)"
		}
		findings = append(findings, sdk.Finding{
			Rule:     r.Name(),
			Message:  message,
			File:     ctx.File,
			Location: sdk.LocationFromRange(gap.next.Range()),
			Severity: sdk.SeverityWarning,
		})
	}

	return findings, nil
}

// fixContent adds the missing blank lines between blocks and removes the excess
// ones.
func (r *BlankLineBetweenBlocksRule) fixContent(content []byte, filePath string, minLines, maxLines int) ([]byte, error) {
	syntaxFile, diags := hclsyntax.ParseConfig(content, filePath, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, diags
	}

	hclFile, ok := syntaxFile.Body.(*hclsyntax.Body)
	if !ok {
		return content, nil
	}

	gaps := findBadGaps(hclFile, content, minLines, maxLines)
	if len(gaps) == 0 {
		return content, nil
	}
	addAfter := make(map[int]int)
	remove := make(map[int]bool)
	for _, gap := range gaps {
		addAfter[gap.after] = gap.missing
		for _, lineNum := range gap.excess {
			remove[lineNum] = true
		}
	}

	var result []string
	for i, line := range splitLines(content) {
		if remove[i+1] {
			continue
		}
		result = append(result, line)
		for range addAfter[i+1] {
			result = append(result, "")
		}
	}

	return []byte(strings.Join(result, "\n") + "\n"), nil
}

// Fix corrects blank line issues between blocks.
func (r *BlankLineBetweenBlocksRule) Fix(ctx *sdk.Context, _ *hcl.File) (*sdk.FixResult, error) {
	content, err := os.ReadFile(ctx.File)
	if err != nil {
		return nil, err
	}
	minLines, maxLines := r.getBlankLineConfig(ctx.Options)
	newContent, err := r.fixContent(content, ctx.File, minLines, maxLines)
	if err != nil {
		return nil, err
	}
	return WholeFileEdit(content, newContent), nil
}

// NoEmptyBlocksRule ensures blocks have content.
type NoEmptyBlocksRule struct{}

// Name returns the rule identifier.
func (r *NoEmptyBlocksRule) Name() string {
	return "style.no-empty-blocks"
}

// Description returns a human-readable description of the rule.
func (r *NoEmptyBlocksRule) Description() string {
	return "Ensures blocks are not empty (have at least one attribute or nested block)"
}

// defaultAllowedEmptyBlocks are block types that are allowed to be empty by default.
var defaultAllowedEmptyBlocks = map[string]bool{
	"terraform":          true,
	"required_providers": true,
}

// getAllowedEmptyBlocks returns the set of block types allowed to be empty.
func (r *NoEmptyBlocksRule) getAllowedEmptyBlocks(config map[string]any) map[string]bool {
	allowed := make(map[string]bool)

	// Start with defaults
	for k, v := range defaultAllowedEmptyBlocks {
		allowed[k] = v
	}

	if config == nil {
		return allowed
	}

	options, ok := config["options"].(map[string]any)
	if !ok {
		return allowed
	}

	// Get additional allowed blocks from config
	if allowedList, ok := options["allowed_blocks"].([]any); ok {
		for _, item := range allowedList {
			if blockType, ok := item.(string); ok {
				allowed[blockType] = true
			}
		}
	}

	// Check if defaults should be overridden
	if override, ok := options["override_defaults"].(bool); ok && override {
		// Clear defaults, only use config-specified blocks
		allowed = make(map[string]bool)
		if allowedList, ok := options["allowed_blocks"].([]any); ok {
			for _, item := range allowedList {
				if blockType, ok := item.(string); ok {
					allowed[blockType] = true
				}
			}
		}
	}

	return allowed
}

// Check examines the file for empty blocks.
func (r *NoEmptyBlocksRule) Check(ctx *sdk.Context, file *hcl.File) ([]sdk.Finding, error) {
	var findings []sdk.Finding

	hclFile, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return findings, nil
	}

	// Get allowed empty blocks from config
	allowedEmpty := r.getAllowedEmptyBlocks(ctx.Options)

	for _, block := range hclFile.Blocks {
		// Skip allowed empty block types
		if allowedEmpty[block.Type] {
			continue
		}

		body := block.Body
		if len(body.Attributes) == 0 && len(body.Blocks) == 0 {
			findings = append(findings, sdk.Finding{
				Rule:     r.Name(),
				Message:  "Empty block",
				File:     ctx.File,
				Location: sdk.LocationFromRange(block.Range()),
				Severity: sdk.SeverityInfo,
			})
		}
	}

	return findings, nil
}
