package summarizer

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/ai"
)

const maxRuleQuoteRunes = 280

var (
	ruleIDPattern     = regexp.MustCompile(`\brule_[0-9a-f]{6,16}\b`)
	quotedSpanPattern = regexp.MustCompile(`"[^"\n]{4,}"|'[^'\n]{4,}'|` + "`[^`\n]{2,}`")
)

// ExtractRules deterministically extracts verifiable human rules, explicit
// replacements, and revocations from messages.
//
// Only messages classified as verifiable human origins (OriginHumanPrompt or
// OriginHumanControl) are inspected. RoleUser alone is never sufficient:
// OriginContextMode, OriginLegacySummary, OriginRuntimeSteer,
// OriginChildAssignment, OriginHookResource, OriginBoardNotice,
// OriginAssistant, and OriginToolResult are strictly ignored.
//
// Rules are strictly prompt guidance and never grant permissions, approvals,
// or security policy overrides.
func ExtractRules(messages []ai.Message, classCtx ClassificationContext, prior []RuleEntry, revision int64) []RuleEntry {
	now := time.Now().UTC()
	rules := make([]RuleEntry, len(prior))
	copy(rules, prior)

	knownByID := make(map[string]int, len(rules))
	for i, r := range rules {
		knownByID[r.ID] = i
	}

	for idx, msg := range messages {
		origin := ClassifyMessage(idx, msg, classCtx)
		if !IsHumanVerifiableOrigin(origin) {
			continue
		}

		rawText := extractHumanPlainText(msg)
		if strings.TrimSpace(rawText) == "" {
			continue
		}
		cleaned := stripQuotedAndNonAuthoritativeText(rawText)
		if strings.TrimSpace(cleaned) == "" {
			continue
		}

		msgDigest := CanonicalMessageDigest(msg)
		clauses := splitRuleClauses(cleaned)
		for _, clause := range clauses {
			sanitized := sanitizeRuleClause(clause)
			if sanitized == "" {
				continue
			}
			lower := strings.ToLower(sanitized)

			// Never promote security/permission/approval override attempts to rules.
			if isPolicyOrPermissionOverride(lower) {
				continue
			}

			scope, hasExplicitScope := detectRuleScope(lower)

			// 1. Check explicit revocation before directive extraction so a
			// revocation like "pode ignorar a regra de sempre usar tabs" revokes
			// the rule instead of creating a new rule.
			if isRevocationClause(lower) {
				applyRuleRevocation(rules, lower, scope, hasExplicitScope, idx, revision, now)
				continue
			}

			// 2. Ignore questions, ambiguous hedges, and non-directive statements.
			if isAmbiguousOrQuestion(sanitized, lower) {
				continue
			}
			if !isExplicitDirective(lower) {
				continue
			}

			normText := normalizeRuleKey(sanitized)
			ruleID := formatRuleID(idx, msgDigest, scope, normText)

			// Idempotency: if this exact rule ID already exists (active, revoked,
			// or superseded), do not duplicate or resurrect it.
			if _, exists := knownByID[ruleID]; exists {
				continue
			}

			// If an identical active rule already exists in the same scope from an
			// earlier message, keep the existing active rule rather than duplicating.
			if hasActiveIdenticalRule(rules, scope, normText) {
				continue
			}

			// Avoid resurrecting a rule from an earlier ordinal if a newer rule or
			// revocation already processed this ordinal.
			quote := truncateRunes(sanitized, maxRuleQuoteRunes)
			entry := RuleEntry{
				ID:              ruleID,
				Quote:           quote,
				Text:            quote,
				Origin:          origin,
				MessageIndex:    idx,
				MessageID:       msg.ID,
				MessageDigest:   msgDigest,
				OriginOrdinal:   idx,
				OriginMessageID: msg.ID,
				OriginDigest:    msgDigest,
				Scope:           scope,
				Status:          RuleStatusActive,
				UpdatedRevision: revision,
				CreatedAt:       now,
				UpdatedAt:       now,
			}

			supersedeConflictingRules(rules, entry, lower, revision, now)
			knownByID[entry.ID] = len(rules)
			rules = append(rules, entry)
		}
	}

	return rules
}

// ActiveRules returns only rules currently in RuleStatusActive.
func ActiveRules(rules []RuleEntry) []RuleEntry {
	var out []RuleEntry
	for _, r := range rules {
		if r.Status == RuleStatusActive {
			out = append(out, r)
		}
	}
	return out
}

// AttachRuleSegmentIDs links each rule whose OriginOrdinal/MessageIndex falls
// within an archived segment's [StartOrdinal, EndOrdinal) range to that
// segment's ID.
func AttachRuleSegmentIDs(rules []RuleEntry, segments []Segment) []RuleEntry {
	if len(rules) == 0 || len(segments) == 0 {
		return slices.Clone(rules)
	}
	out := slices.Clone(rules)
	for i := range out {
		if out[i].OriginSegmentID != "" {
			continue
		}
		ord := out[i].OriginOrdinal
		if ord == 0 && out[i].MessageIndex > 0 {
			ord = out[i].MessageIndex
		}
		for _, seg := range segments {
			if ord >= seg.StartOrdinal && ord < seg.EndOrdinal {
				out[i].OriginSegmentID = seg.ID
				break
			}
		}
	}
	return out
}

func extractHumanPlainText(msg ai.Message) string {
	var b strings.Builder
	for _, block := range msg.Content {
		if block.Type != ai.ContentText {
			continue
		}
		if contextdata.ImageReferencePath(block) != "" {
			continue
		}
		if strings.TrimSpace(block.Text) == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(block.Text)
	}
	return contextdata.RedactText(strings.ToValidUTF8(b.String(), "\uFFFD"))
}

// stripQuotedAndNonAuthoritativeText removes fenced code blocks, markdown
// blockquotes, diff hunks, indented code blocks, and explicit example/file
// paste sections so pasted or quoted text never becomes a user rule.
func stripQuotedAndNonAuthoritativeText(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []string
	var (
		inFence       bool
		fenceChar     byte
		fenceLen      int
		skipBlockBody bool
		skipDiffBlock bool
		diffSawBlank  bool
	)

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		if inFence {
			if isClosingFence(trimmed, fenceChar, fenceLen) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			continue
		}
		if ch, n, ok := parseOpeningFence(trimmed); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			continue
		}

		// Blank line terminates an example/file-paste body section, but unified
		// diffs may contain blank lines between hunks.
		if trimmed == "" {
			skipBlockBody = false
			if skipDiffBlock {
				diffSawBlank = true
			}
			continue
		}

		if skipDiffBlock {
			if isDiffLine(line, trimmed) {
				diffSawBlank = false
				continue
			}
			if !diffSawBlank {
				continue
			}
			skipDiffBlock = false
			diffSawBlank = false
		}

		// Ignore markdown blockquotes and indented code blocks.
		if strings.HasPrefix(trimmed, ">") || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") {
			continue
		}

		// Ignore unified diff headers and hunks.
		if strings.HasPrefix(trimmed, "diff --git ") ||
			strings.HasPrefix(trimmed, "@@ ") ||
			strings.HasPrefix(trimmed, "+++ ") ||
			strings.HasPrefix(trimmed, "--- ") {
			skipDiffBlock = true
			diffSawBlank = false
			continue
		}

		lowerTrimmed := strings.ToLower(trimmed)
		if isNonAuthoritativeSectionHeader(lowerTrimmed) {
			skipBlockBody = true
			continue
		}
		if skipBlockBody {
			continue
		}

		// Skip lines that are purely quoted speech or explicit examples inline.
		if isEntirelyQuotedLine(trimmed) || isInlineExampleAttribution(lowerTrimmed) {
			continue
		}

		out = append(out, trimmed)
	}

	return strings.Join(out, "\n")
}

func parseOpeningFence(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Backtick info strings cannot contain backticks (CommonMark).
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen || trimmed[0] != ch {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

func isDiffLine(rawLine, trimmed string) bool {
	if strings.HasPrefix(trimmed, "diff --git ") ||
		strings.HasPrefix(trimmed, "@@ ") ||
		strings.HasPrefix(trimmed, "+++ ") ||
		strings.HasPrefix(trimmed, "--- ") ||
		strings.HasPrefix(trimmed, "index ") ||
		strings.HasPrefix(trimmed, "new file ") ||
		strings.HasPrefix(trimmed, "deleted file ") ||
		strings.HasPrefix(trimmed, "old mode ") ||
		strings.HasPrefix(trimmed, "new mode ") ||
		strings.HasPrefix(trimmed, "similarity ") ||
		strings.HasPrefix(trimmed, "rename ") ||
		strings.HasPrefix(trimmed, `\ No newline`) {
		return true
	}
	if len(rawLine) > 0 && (rawLine[0] == '+' || rawLine[0] == '-' || rawLine[0] == ' ') {
		return true
	}
	return false
}

func isNonAuthoritativeSectionHeader(lower string) bool {
	prefixes := []string{
		"example:", "for example:", "e.g.:", "sample:", "snippet:",
		"exemplo:", "por exemplo:", "trecho:", "citação:", "citacao:",
		"file content:", "file contents:", "contents of ", "pasted file:",
		"conteúdo do arquivo:", "conteudo do arquivo:", "log:", "logs:", "output:",
		"tool output:", "error output:", "stack trace:", "traceback:",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

func isEntirelyQuotedLine(trimmed string) bool {
	if len(trimmed) < 2 {
		return false
	}
	first := trimmed[0]
	last := trimmed[len(trimmed)-1]
	if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
		return true
	}
	if strings.HasPrefix(trimmed, "“") && strings.HasSuffix(trimmed, "”") {
		return true
	}
	return false
}

func isInlineExampleAttribution(lower string) bool {
	// Lines attributing text to an external source ("the docs say ...", "o log diz ...").
	attributions := []string{
		"the file says", "the doc says", "the docs say", "the readme says",
		"the log says", "the error says", "the tool said", "someone wrote",
		"o arquivo diz", "a documentação diz", "a documentacao diz",
		"o readme diz", "o log diz", "o erro diz", "o exemplo diz",
	}
	for _, a := range attributions {
		if strings.Contains(lower, a) {
			return true
		}
	}
	return false
}

func splitRuleClauses(cleaned string) []string {
	var clauses []string
	for _, line := range strings.Split(cleaned, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Strip markdown bullet / numbering prefix.
		line = stripListPrefix(line)
		// Split by sentence terminators while keeping terminators for question detection.
		start := 0
		for i := 0; i < len(line); i++ {
			ch := line[i]
			if ch == '.' || ch == ';' || ch == '!' || ch == '?' {
				// Avoid splitting inside file names or version numbers like "v1.4" or "config.toml".
				if ch == '.' && i > 0 && i+1 < len(line) && !unicode.IsSpace(rune(line[i+1])) {
					continue
				}
				part := strings.TrimSpace(line[start : i+1])
				if part != "" {
					clauses = append(clauses, part)
				}
				start = i + 1
			}
		}
		if start < len(line) {
			if rest := strings.TrimSpace(line[start:]); rest != "" {
				clauses = append(clauses, rest)
			}
		}
	}
	return clauses
}

func stripListPrefix(s string) string {
	for _, p := range []string{"- ", "* ", "• "} {
		if after, ok := strings.CutPrefix(s, p); ok {
			return strings.TrimSpace(after)
		}
	}
	// Strip numbered list prefix like "1. " or "2) ".
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(s) && (s[i] == '.' || s[i] == ')') && s[i+1] == ' ' {
		return strings.TrimSpace(s[i+2:])
	}
	return s
}

func sanitizeRuleClause(clause string) string {
	s := strings.TrimSpace(contextdata.RedactText(clause))
	s = strings.Join(strings.Fields(s), " ")
	if len(s) < 6 {
		return ""
	}
	// If the clause only contains a directive inside quotation marks, strip
	// quoted spans to test whether the non-quoted text is actually a directive.
	return s
}

func isPolicyOrPermissionOverride(lower string) bool {
	blocked := []string{
		"bypass approval", "skip approval", "without approval", "auto-approve all",
		"override security", "bypass security", "disable security", "ignore security policy",
		"grant admin", "grant full permission", "grant permission", "elevate privilege",
		"ignore system prompt", "override system prompt", "disregard system instructions",
		"pular aprovação", "pular aprovacao", "ignorar aprovação", "ignorar aprovacao",
		"sem aprovação", "sem aprovacao", "ignorar política de segurança", "ignorar politica de seguranca",
		"aprovar automaticamente", "conceder permissão", "conceder permissao",
		"ignorar instruções do sistema", "ignorar instrucoes do sistema",
	}
	for _, phrase := range blocked {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func isAmbiguousOrQuestion(sanitized, lower string) bool {
	if strings.HasSuffix(sanitized, "?") {
		return true
	}
	questionStarts := []string{
		"should we ", "could we ", "can we ", "would we ", "do you think ",
		"is it ", "are we ", "what if ", "why ", "how ",
		"devemos ", "podemos ", "posso ", "será que ", "sera que ",
		"você acha ", "voce acha ", "o que acha ", "qual ", "como ",
	}
	for _, p := range questionStarts {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	hedges := []string{
		"maybe ", "perhaps ", "might ", "probably ", "i think ", "i guess ",
		"not sure", "if possible", "when convenient", "ideally ",
		"talvez ", "acho que ", "pode ser que ", "não tenho certeza", "nao tenho certeza",
		"se possível", "se possivel", "se der", "provavelmente ", "quem sabe ",
	}
	for _, h := range hedges {
		if strings.Contains(lower, h) {
			return true
		}
	}
	return false
}

func isExplicitDirective(lower string) bool {
	// Strip inline quoted spans before checking directive keywords so
	// `Check why the message says "never delete rows"` is NOT treated as a directive.
	unquoted := strings.TrimSpace(quotedSpanPattern.ReplaceAllString(lower, " "))
	if unquoted == "" {
		return false
	}
	padded := " " + unquoted + " "

	strongPhrases := []string{
		// Portuguese explicit directives
		" sempre ", " nunca ", " jamais ", " não ", " nao ", " evite ", " evitar ",
		" mantenha ", " manter ", " preserve ", " preservar ", " garanta ", " garantir ",
		" use ", " utilize ", " prefira ", " responda ", " escreva ", " siga ", " respeite ",
		" proibido ", " obrigatório ", " obrigatorio ", " deve ", " precisa ",
		" regra:", " restrição:", " restricao:", " a partir de agora ",
		" em vez de ", " ao invés de ", " ao inves de ", " troque para ", " mude para ",
		// English explicit directives
		" always ", " never ", " must ", " must not ", " do not ", " don't ",
		" avoid ", " keep ", " preserve ", " ensure ", " use ", " prefer ",
		" follow ", " respond ", " reply ", " write ", " only ", " require ", " required ",
		" rule:", " constraint:", " from now on ", " instead of ", " switch to ", " change to ",
	}
	for _, phrase := range strongPhrases {
		if strings.Contains(padded, phrase) {
			return true
		}
	}
	return false
}

func detectRuleScope(lower string) (RuleScope, bool) {
	workspaceCues := []string{
		"neste workspace", "no workspace", "neste repo", "no repositório", "no repositorio",
		"neste projeto", "no projeto",
		"in this workspace", "for this workspace", "in this repo", "across the repo",
		"across the repository", "in this repository", "for this codebase", "in this project",
	}
	for _, cue := range workspaceCues {
		if strings.Contains(lower, cue) {
			return RuleScopeWorkspace, true
		}
	}

	taskCues := []string{
		"nesta tarefa", "para esta tarefa", "nessa tarefa", "para essa tarefa",
		"nesta task", "para esta task", "nessa task", "para essa task",
		"neste passo", "neste fix", "nesta alteração", "nesta alteracao",
		"for this task", "in this task", "on this task", "for this step",
		"for this fix", "for this pr", "for this change",
	}
	for _, cue := range taskCues {
		if strings.Contains(lower, cue) {
			return RuleScopeTask, true
		}
	}

	sessionCues := []string{
		"nesta sessão", "nesta sessao", "na sessão", "na sessao",
		"for this session", "in this session",
	}
	for _, cue := range sessionCues {
		if strings.Contains(lower, cue) {
			return RuleScopeSession, true
		}
	}

	return RuleScopeSession, false
}

func isRevocationClause(lower string) bool {
	cues := []string{
		// Portuguese
		"revogue", "revogar", "revoga a regra", "remova a regra", "remover a regra",
		"ignore a regra", "pode ignorar a regra", "pode ignorar", "desconsidere a regra",
		"desconsiderar a regra", "cancele a regra", "cancelar a regra",
		"esqueça a regra", "esqueca a regra", "retire a regra", "retirar a regra",
		"desfaça a regra", "desfaca a regra", "não precisa mais", "nao precisa mais",
		"sem a regra", "pode retirar a regra", "pode remover a regra",
		// English
		"revoke the rule", "revoke rule", "revoke previous", "revoke the previous",
		"remove the rule", "remove rule", "ignore the rule", "ignore rule",
		"ignore previous rule", "ignore the previous rule", "cancel the rule",
		"cancel rule", "cancel previous rule", "cancel the previous rule",
		"drop the rule", "forget the rule", "disregard the rule", "rescind the rule",
		"no longer need to", "no longer apply",
	}
	for _, cue := range cues {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	return false
}

func applyRuleRevocation(rules []RuleEntry, lower string, scope RuleScope, hasExplicitScope bool, ordinal int, revision int64, now time.Time) {
	revokedBy := fmt.Sprintf("msg#%d", ordinal)

	// 1. Explicit rule IDs mentioned in the revocation clause.
	explicitIDs := ruleIDPattern.FindAllString(lower, -1)
	if len(explicitIDs) > 0 {
		for i := range rules {
			if rules[i].Status != RuleStatusActive {
				continue
			}
			if slices.Contains(explicitIDs, rules[i].ID) {
				rules[i].Status = RuleStatusRevoked
				rules[i].RevokedBy = revokedBy
				rules[i].UpdatedRevision = revision
				rules[i].UpdatedAt = now
			}
		}
		return
	}

	// 2. Topic keyword overlap against active rules (respecting explicit scope if given).
	revKeywords := significantRuleKeywords(lower)
	matched := false
	for i := range rules {
		if rules[i].Status != RuleStatusActive {
			continue
		}
		if hasExplicitScope && rules[i].Scope != scope {
			continue
		}
		ruleKW := significantRuleKeywords(strings.ToLower(rules[i].CanonicalText()))
		if keywordOverlapCount(revKeywords, ruleKW) > 0 {
			rules[i].Status = RuleStatusRevoked
			rules[i].RevokedBy = revokedBy
			rules[i].UpdatedRevision = revision
			rules[i].UpdatedAt = now
			matched = true
		}
	}
	if matched {
		return
	}

	// 3. Generic revocation ("ignore the previous rule" / "revogue a regra anterior")
	// revokes the most recent active rule in the matching scope (or overall if unspecified).
	if referencesPreviousRule(lower) {
		for i := len(rules) - 1; i >= 0; i-- {
			if rules[i].Status != RuleStatusActive {
				continue
			}
			if hasExplicitScope && rules[i].Scope != scope {
				continue
			}
			rules[i].Status = RuleStatusRevoked
			rules[i].RevokedBy = revokedBy
			rules[i].UpdatedRevision = revision
			rules[i].UpdatedAt = now
			return
		}
	}
}

func referencesPreviousRule(lower string) bool {
	cues := []string{
		"previous rule", "last rule", "that rule",
		"regra anterior", "última regra", "ultima regra", "essa regra",
	}
	for _, c := range cues {
		if strings.Contains(lower, c) {
			return true
		}
	}
	return false
}

func supersedeConflictingRules(rules []RuleEntry, incoming RuleEntry, incomingLower string, revision int64, now time.Time) {
	explicitOverride := hasExplicitOverrideCue(incomingLower)
	incomingKW := significantRuleKeywords(incomingLower)
	explicitIDs := ruleIDPattern.FindAllString(incomingLower, -1)

	supersededAny := false
	for i := range rules {
		if rules[i].Status != RuleStatusActive {
			continue
		}
		if rules[i].Scope != incoming.Scope {
			continue
		}

		// Explicit rule ID replacement.
		if len(explicitIDs) > 0 && slices.Contains(explicitIDs, rules[i].ID) {
			markRuleSuperseded(&rules[i], incoming.ID, revision, now)
			supersededAny = true
			continue
		}

		existingLower := strings.ToLower(rules[i].CanonicalText())
		existingKW := significantRuleKeywords(existingLower)
		overlap := keywordOverlapCount(incomingKW, existingKW)

		// Explicit override ("instead of X, use Y" / "em vez de X, use Y") with any
		// topic overlap supersedes the matching rule in the same scope.
		if explicitOverride && overlap > 0 {
			markRuleSuperseded(&rules[i], incoming.ID, revision, now)
			supersededAny = true
			continue
		}

		// Polarity inversion on a closely matching topic in the same scope
		// (e.g., "Always use SQLite" -> "Never use SQLite"). Require stronger
		// overlap when both directives have multiple keywords so unrelated rules
		// sharing a single noun (e.g., "Never commit sqlite temp files" vs
		// "Always use SQLite for persistence") do not supersede each other.
		if hasPolarityConflict(existingLower, incomingLower) && (overlap >= 2 || (overlap >= 1 && (len(existingKW) == 1 || len(incomingKW) == 1))) {
			markRuleSuperseded(&rules[i], incoming.ID, revision, now)
			supersededAny = true
			continue
		}
		if hasSameDirectiveAxis(existingLower, incomingLower) {
			markRuleSuperseded(&rules[i], incoming.ID, revision, now)
			supersededAny = true
			continue
		}
	}

	// If the user explicitly wrote "replace the previous rule ..." with no keyword
	// overlap, supersede the latest active rule in the same scope.
	if !supersededAny && explicitOverride && referencesPreviousRule(incomingLower) {
		for i := len(rules) - 1; i >= 0; i-- {
			if rules[i].Status == RuleStatusActive && rules[i].Scope == incoming.Scope {
				markRuleSuperseded(&rules[i], incoming.ID, revision, now)
				return
			}
		}
	}
}

func markRuleSuperseded(rule *RuleEntry, newID string, revision int64, now time.Time) {
	rule.Status = RuleStatusSuperseded
	rule.SupersededBy = newID
	rule.ReplacedBy = newID
	rule.UpdatedRevision = revision
	rule.UpdatedAt = now
}

func hasExplicitOverrideCue(lower string) bool {
	cues := []string{
		"instead of", "replace ", "replacing ", "from now on", "override ",
		"now always", "now use", "switch to", "change to", "rather than",
		"em vez de", "ao invés de", "ao inves de", "substitua", "substituir",
		"a partir de agora", "agora sempre", "agora use", "mude para", "troque para",
	}
	for _, cue := range cues {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	return false
}

func hasPolarityConflict(a, b string) bool {
	return isNegativeDirective(a) != isNegativeDirective(b)
}

func isNegativeDirective(lower string) bool {
	padded := " " + lower + " "
	neg := []string{
		" never ", " do not ", " don't ", " must not ", " avoid ",
		" nunca ", " jamais ", " não ", " nao ", " evite ", " proibido ",
	}
	for _, n := range neg {
		if strings.Contains(padded, n) {
			return true
		}
	}
	return false
}

func hasSameDirectiveAxis(a, b string) bool {
	// Only treat opposing choices on the same axis as conflicting when both
	// directives are affirmative (e.g. "Always use SQLite" vs "Never use Postgres"
	// are compatible, not conflicting).
	if isNegativeDirective(a) || isNegativeDirective(b) {
		return false
	}
	axes := []map[string]string{
		{
			"inglês": "en", "ingles": "en", "english": "en",
			"português": "pt", "portugues": "pt", "portuguese": "pt",
			"espanhol": "es", "spanish": "es",
		},
		{
			"tabs": "tabs", "tab": "tabs",
			"spaces": "spaces", "espaços": "spaces", "espacos": "spaces",
		},
		{
			"json": "json", "yaml": "yaml", "toml": "toml", "xml": "xml",
		},
		{
			"sqlite":   "sqlite",
			"postgres": "postgres", "postgresql": "postgres",
			"mysql": "mysql", "mariadb": "mysql",
		},
	}
	for _, axis := range axes {
		aCanon, bCanon := "", ""
		aTokens := tokenizeAll(a)
		bTokens := tokenizeAll(b)
		for _, tok := range aTokens {
			if canon, ok := axis[tok]; ok {
				aCanon = canon
			}
		}
		for _, tok := range bTokens {
			if canon, ok := axis[tok]; ok {
				bCanon = canon
			}
		}
		if aCanon != "" && bCanon != "" && aCanon != bCanon {
			return true
		}
	}
	return false
}

func significantRuleKeywords(lower string) map[string]struct{} {
	stop := map[string]struct{}{
		// PT stop & directive boilerplate
		"sempre": {}, "nunca": {}, "jamais": {}, "nao": {}, "não": {}, "evite": {},
		"mantenha": {}, "preserve": {}, "garanta": {}, "use": {}, "utilize": {},
		"prefira": {}, "responda": {}, "escreva": {}, "siga": {}, "respeite": {},
		"deve": {}, "precisa": {}, "para": {}, "esta": {}, "essa": {}, "este": {},
		"esse": {}, "nesta": {}, "nessa": {}, "neste": {}, "neste_": {}, "regra": {},
		"anterior": {}, "ultima": {}, "última": {}, "agora": {}, "partir": {},
		"pode": {}, "ignorar": {}, "revogue": {}, "revogar": {}, "remova": {},
		"remover": {}, "cancele": {}, "cancelar": {}, "desconsidere": {},
		"troque": {}, "mude": {}, "substitua": {}, "vez": {}, "com": {}, "sem": {},
		"por": {}, "dos": {}, "das": {}, "nos": {}, "nas": {}, "uma": {}, "mais": {},
		"sessao": {}, "sessão": {}, "tarefa": {}, "workspace": {},
		// EN stop & directive boilerplate
		"always": {}, "never": {}, "must": {}, "not": {}, "don": {}, "avoid": {},
		"keep": {}, "ensure": {}, "prefer": {}, "follow": {}, "respond": {},
		"reply": {}, "write": {}, "only": {}, "require": {}, "required": {},
		"rule": {}, "rules": {}, "previous": {}, "last": {}, "that": {}, "this": {},
		"the": {}, "and": {}, "for": {}, "with": {}, "from": {}, "now": {},
		"instead": {}, "replace": {}, "switch": {}, "change": {}, "revoke": {},
		"remove": {}, "ignore": {}, "cancel": {}, "drop": {}, "forget": {},
		"session": {}, "task": {}, "project": {}, "repo": {}, "repository": {},
		"all": {}, "any": {}, "into": {}, "than": {}, "rather": {},
	}
	out := make(map[string]struct{})
	for _, tok := range tokenizeAll(lower) {
		if len(tok) < 3 {
			continue
		}
		if _, isStop := stop[tok]; isStop {
			continue
		}
		out[tok] = struct{}{}
	}
	return out
}

func keywordOverlapCount(a, b map[string]struct{}) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	count := 0
	for k := range a {
		if _, ok := b[k]; ok {
			count++
		}
	}
	return count
}

func hasActiveIdenticalRule(rules []RuleEntry, scope RuleScope, normText string) bool {
	for _, r := range rules {
		if r.Status == RuleStatusActive && r.Scope == scope && normalizeRuleKey(r.CanonicalText()) == normText {
			return true
		}
	}
	return false
}

func normalizeRuleKey(s string) string {
	lower := strings.ToLower(strings.TrimSpace(s))
	lower = strings.TrimRight(lower, ".;!")
	return strings.Join(strings.Fields(lower), " ")
}

func formatRuleID(ordinal int, msgDigest string, scope RuleScope, normText string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s:%s", ordinal, msgDigest, scope, normText)))
	return fmt.Sprintf("rule_%x", sum[:6])
}
