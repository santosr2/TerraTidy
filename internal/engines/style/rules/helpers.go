// Package rules provides style rules for TerraTidy.
package rules

import (
	"bytes"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/santosr2/TerraTidy/pkg/sdk"
)

// WholeFileEdit wraps a whole-file rewrite as a single [sdk.TextEdit] that
// covers the original content's byte range. Rules that rewrite the entire file
// (the dominant pattern currently) use this helper to migrate from the legacy
// []byte return to the byte-range [sdk.FixResult] contract without changing
// their algorithm.
//
// Returns nil when newContent is byte-identical to original (no-op fix),
// matching the prior contract where rules returned nil bytes to signal "no
// change". Otherwise returns a single [sdk.TextEdit] spanning the full original
// byte range with newContent as the replacement.
//
// A nil or empty original is treated as length 0 and produces an insertion at
// offset 0 — only valid when the on-disk file is also empty. Passing nil for a
// non-empty file would emit a zero-width insertion (Start=0, End=0) that does
// NOT qualify as a whole-file edit under the engine's apply path (which checks
// End == len(file.Bytes)); callers that want a whole-file rewrite must pass
// the actual file bytes as original.
//
// Exclusive-this-pass semantic: per [sdk.FixResult], when the engine collects a
// whole-file edit (Start == 0 && End == len(content)) in the same pass as
// narrow edits, the whole-file edit is applied alone and the narrow edits are
// discarded for that pass (they re-emit against the rewritten content on the
// next pass). Rules using this helper therefore suppress co-applied narrow
// edits in the same pass — this is intentional and matches the current
// one-fix-per-pass behavior.
func WholeFileEdit(original, newContent []byte) *sdk.FixResult {
	if bytes.Equal(original, newContent) {
		return nil
	}
	return &sdk.FixResult{
		Edits: []sdk.TextEdit{{
			Start:       0,
			End:         len(original),
			Replacement: newContent,
		}},
	}
}

// Case convention regexes for naming validation.
var (
	// snakeCaseRegex matches valid snake_case identifiers.
	snakeCaseRegex = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	// camelCaseRegex matches valid camelCase identifiers.
	camelCaseRegex = regexp.MustCompile(`^[a-z][a-zA-Z0-9]*$`)
	// kebabCaseRegex matches valid kebab-case identifiers.
	kebabCaseRegex = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	// pascalCaseRegex matches valid PascalCase identifiers.
	pascalCaseRegex = regexp.MustCompile(`^[A-Z][a-zA-Z0-9]*$`)
)

// namingCase represents supported naming conventions.
type namingCase string

// Supported naming convention constants.
const (
	snakeCase  namingCase = "snake_case"
	camelCase  namingCase = "camelCase"
	kebabCase  namingCase = "kebab-case"
	pascalCase namingCase = "PascalCase"
	customCase namingCase = "custom"
)

// getOrderedAttrNames returns attribute names from hclsyntax sorted by line number.
func getOrderedAttrNames(syntaxBody *hclsyntax.Body) []string {
	type attrPos struct {
		name string
		line int
	}

	attrs := make([]attrPos, 0, len(syntaxBody.Attributes))
	for name, attr := range syntaxBody.Attributes {
		attrs = append(attrs, attrPos{
			name: name,
			line: attr.Range().Start.Line,
		})
	}

	sort.Slice(attrs, func(i, j int) bool {
		return attrs[i].line < attrs[j].line
	})

	result := make([]string, len(attrs))
	for i, a := range attrs {
		result[i] = a.name
	}
	return result
}

// formatAndCleanBlankLines applies hclwrite.Format and removes leading/trailing blank lines inside blocks.
// It preserves internal blank lines for readability. Block boundaries come from
// the parser: braces also occur in strings, heredocs and object values, where a
// blank line is part of the value. Content that does not parse is returned as is.
func formatAndCleanBlankLines(content []byte) []byte {
	formatted := hclwrite.Format(content)
	file, diags := hclsyntax.ParseConfig(formatted, "", hcl.InitialPos)
	body, ok := file.Body.(*hclsyntax.Body)
	if diags.HasErrors() || !ok {
		return content
	}

	lines := splitLines(formatted)
	remove := make(map[int]bool)
	markEdgeBlankLines(body.Blocks, lines, multiLineComments(formatted), remove)

	var result []byte
	for i, line := range lines {
		if remove[i+1] {
			continue
		}
		result = append(result, line...)
		result = append(result, '\n')
	}
	return result
}

// markEdgeBlankLines adds the edge blank lines of blocks, nested ones included,
// to remove.
func markEdgeBlankLines(blocks hclsyntax.Blocks, lines []string, comments map[int]int, remove map[int]bool) {
	for _, block := range blocks {
		leading, trailing := edgeBlankLines(block, lines, comments)
		for _, lineNum := range slices.Concat(leading, trailing) {
			remove[lineNum] = true
		}
		markEdgeBlankLines(block.Body.Blocks, lines, comments, remove)
	}
}

// edgeBlankLines returns the 1-based numbers of the blank lines directly after
// the opening line of a block and directly before its closing line. A block with
// nothing but blank lines has them in both. An attribute or comment can start on
// the opening line or end on the closing one; its blank lines are not edges.
func edgeBlankLines(block *hclsyntax.Block, lines []string, comments map[int]int) (leading, trailing []int) {
	startLine := block.Range().Start.Line
	endLine := min(block.Range().End.Line, len(lines)+1)
	isEdge := func(lineNum int) bool {
		return isSpacing(lines, lineNum, block.Body.Attributes, comments)
	}

	for lineNum := startLine + 1; lineNum < endLine && isEdge(lineNum); lineNum++ {
		leading = append(leading, lineNum)
	}
	for lineNum := endLine - 1; lineNum > startLine && isEdge(lineNum); lineNum-- {
		trailing = append(trailing, lineNum)
	}
	return leading, trailing
}

// blankRun is a run of consecutive blank lines, as 1-based inclusive line numbers.
type blankRun struct{ start, end int }

// blankRunsBetween returns the runs of blank lines strictly between two lines,
// leaving out those that belong to an attribute or a comment.
func blankRunsBetween(lines []string, endLine, startLine int, attrs hclsyntax.Attributes, comments map[int]int) []blankRun {
	var runs []blankRun
	for lineNum := endLine + 1; lineNum < startLine && lineNum <= len(lines); lineNum++ {
		if !isSpacing(lines, lineNum, attrs, comments) {
			continue
		}
		if last := len(runs) - 1; last >= 0 && runs[last].end == lineNum-1 {
			runs[last].end = lineNum
		} else {
			runs = append(runs, blankRun{start: lineNum, end: lineNum})
		}
	}
	return runs
}

// isSpacing reports whether a line is blank and separates declarations, as
// opposed to a blank line inside an attribute value or a block comment.
func isSpacing(lines []string, lineNum int, attrs hclsyntax.Attributes, comments map[int]int) bool {
	if len(trimLeftWhitespace(lines[lineNum-1])) > 0 {
		return false
	}
	if _, inComment := comments[lineNum]; inComment {
		return false
	}
	for _, attr := range attrs {
		if attr.Range().Start.Line <= lineNum && lineNum <= attr.Range().End.Line {
			return false
		}
	}
	return true
}

// multiLineComments maps every line of a block comment, except its last, to the
// 1-based number of its last line.
func multiLineComments(content []byte) map[int]int {
	tokens, _ := hclsyntax.LexConfig(content, "", hcl.InitialPos)
	comments := make(map[int]int)
	for _, token := range tokens {
		if token.Type != hclsyntax.TokenComment || !bytes.HasPrefix(token.Bytes, []byte("/*")) {
			continue
		}
		for lineNum := token.Range.Start.Line; lineNum < token.Range.End.Line; lineNum++ {
			comments[lineNum] = token.Range.End.Line
		}
	}
	return comments
}

// heredocLines returns the 1-based numbers of the lines that are heredoc text.
// Rules that work line by line must leave them alone: whitespace, blank lines
// and comment markers in there are part of a value.
func heredocLines(content []byte) map[int]bool {
	tokens, _ := hclsyntax.LexConfig(content, "", hcl.InitialPos)
	text := make(map[int]bool)
	var openLines []int
	for _, token := range tokens {
		switch token.Type {
		case hclsyntax.TokenOHeredoc:
			openLines = append(openLines, token.Range.Start.Line)
		case hclsyntax.TokenCHeredoc:
			if len(openLines) == 0 {
				continue
			}
			for lineNum := openLines[len(openLines)-1] + 1; lineNum < token.Range.Start.Line; lineNum++ {
				text[lineNum] = true
			}
			openLines = openLines[:len(openLines)-1]
		default:
		}
	}
	return text
}

// splitLines splits content into lines.
func splitLines(content []byte) []string {
	var lines []string
	start := 0
	for i, b := range content {
		if b == '\n' {
			lines = append(lines, string(content[start:i]))
			start = i + 1
		}
	}
	if start < len(content) {
		lines = append(lines, string(content[start:]))
	}
	return lines
}

// trimLeftWhitespace trims leading whitespace from a string.
func trimLeftWhitespace(s string) string {
	for i, r := range s {
		if r != ' ' && r != '\t' {
			return s[i:]
		}
	}
	return ""
}

// hasCommentBetween checks if there's a comment line between two line numbers.
// Line numbers are 1-indexed (HCL convention).
func hasCommentBetween(lines []string, endLine, startLine int) bool {
	for lineNum := endLine + 1; lineNum < startLine; lineNum++ {
		if lineNum-1 >= len(lines) {
			continue
		}
		line := lines[lineNum-1]
		trimmed := strings.TrimSpace(line)

		// Check if line is a comment
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			return true
		}
	}
	return false
}

// blockKey creates a unique key for a block based on type and labels.
func blockKey(blockType string, labels []string) string {
	key := blockType
	for _, l := range labels {
		key += "." + l
	}
	return key
}

// findAttribute finds an attribute by name in the attributes map.
func findAttribute(attrs hclsyntax.Attributes, name string) *hclsyntax.Attribute {
	if attr, ok := attrs[name]; ok {
		return attr
	}
	return nil
}

// findNestedBlock finds a nested block by type in the blocks slice.
func findNestedBlock(blocks hclsyntax.Blocks, blockType string) *hclsyntax.Block {
	for _, b := range blocks {
		if b.Type == blockType {
			return b
		}
	}
	return nil
}

// isSnakeCase checks if a string is valid snake_case.
func isSnakeCase(s string) bool {
	return snakeCaseRegex.MatchString(s)
}

// isCamelCase checks if a string is valid camelCase.
func isCamelCase(s string) bool {
	return camelCaseRegex.MatchString(s)
}

// isKebabCase checks if a string is valid kebab-case.
func isKebabCase(s string) bool {
	return kebabCaseRegex.MatchString(s)
}

// isPascalCase checks if a string is valid PascalCase.
func isPascalCase(s string) bool {
	return pascalCaseRegex.MatchString(s)
}

// matchesCustomPattern checks if a string matches a custom regex pattern.
func matchesCustomPattern(s, pattern string) bool {
	if pattern == "" {
		return true
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(s)
}

// validateNaming checks if a name matches the specified naming convention.
// Returns (isValid, caseName) where caseName is the human-readable convention name.
func validateNaming(name string, convention namingCase, customPattern string) (bool, string) {
	switch convention {
	case camelCase:
		return isCamelCase(name), "camelCase"
	case kebabCase:
		return isKebabCase(name), "kebab-case"
	case pascalCase:
		return isPascalCase(name), "PascalCase"
	case customCase:
		if customPattern == "" {
			return true, "custom"
		}
		return matchesCustomPattern(name, customPattern), "custom pattern"
	default:
		// Default to snake_case
		return isSnakeCase(name), "snake_case"
	}
}

// getNamingConventionFromConfig extracts naming convention settings from rule config.
// Returns (convention, customPattern).
func getNamingConventionFromConfig(config map[string]any) (namingCase, string) {
	if config == nil {
		return snakeCase, ""
	}

	options, ok := config["options"].(map[string]any)
	if !ok {
		return snakeCase, ""
	}

	convention := snakeCase
	if caseStr, ok := options["case"].(string); ok {
		switch caseStr {
		case "snake_case":
			convention = snakeCase
		case "camelCase":
			convention = camelCase
		case "kebab-case":
			convention = kebabCase
		case "PascalCase":
			convention = pascalCase
		case "custom":
			convention = customCase
		default:
			convention = snakeCase
		}
	}

	customPattern := ""
	if pattern, ok := options["pattern"].(string); ok {
		customPattern = pattern
	}

	return convention, customPattern
}

// getAttributeOrderFromConfig extracts attribute ordering configuration from rule config.
// Returns a map of attribute name to position, and the default order if not configured.
func getAttributeOrderFromConfig(config map[string]any, defaultOrder map[string]int) map[string]int {
	if config == nil {
		return defaultOrder
	}

	options, ok := config["options"].(map[string]any)
	if !ok {
		return defaultOrder
	}

	orderList, ok := options["order"].([]any)
	if !ok {
		return defaultOrder
	}

	// Build order map from the list
	customOrder := make(map[string]int)
	for i, item := range orderList {
		if name, ok := item.(string); ok {
			customOrder[name] = i + 1
		}
	}

	if len(customOrder) == 0 {
		return defaultOrder
	}

	return customOrder
}

// matchBlockLabels checks if block labels match expected labels.
func matchBlockLabels(labels, expectedLabels []string) bool {
	if len(labels) != len(expectedLabels) {
		return false
	}
	for i, l := range labels {
		if l != expectedLabels[i] {
			return false
		}
	}
	return true
}

// findSyntaxBody finds the syntax body for a block matching the given type and labels.
func findSyntaxBody(syntaxFile *hclsyntax.Body, blockType string, blockLabels []string) *hclsyntax.Body {
	for _, block := range syntaxFile.Blocks {
		if block.Type != blockType {
			continue
		}
		if matchBlockLabels(block.Labels, blockLabels) {
			return block.Body
		}
	}
	return nil
}

// findWriteBlock finds a block in hclwrite file matching the given type and labels.
func findWriteBlock(writeFile *hclwrite.File, blockType string, blockLabels []string) *hclwrite.Block {
	for _, block := range writeFile.Body().Blocks() {
		if block.Type() != blockType {
			continue
		}
		if matchBlockLabels(block.Labels(), blockLabels) {
			return block
		}
	}
	return nil
}

// parseBothFormats parses content with both hclsyntax (for positions) and hclwrite (for modifications).
func parseBothFormats(content []byte, filePath string) (*hclsyntax.Body, *hclwrite.File, error) {
	// Parse with hclsyntax to get attribute ordering
	syntaxFile, diags := hclsyntax.ParseConfig(content, filePath, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, nil, diags
	}

	syntaxBody, ok := syntaxFile.Body.(*hclsyntax.Body)
	if !ok {
		return nil, nil, nil
	}

	// Parse with hclwrite for modifications
	writeFile, diags := hclwrite.ParseConfig(content, filePath, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, nil, diags
	}

	return syntaxBody, writeFile, nil
}
