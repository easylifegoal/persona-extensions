package ledger

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	ApplicabilityMergeOff        = "off"
	ApplicabilityMergeShadow     = "shadow"
	ApplicabilityMergeOn         = "on"
	ApplicabilityMergeEnv        = "ENKEEP_APPLICABILITY_MERGE"
	ApplicabilityMergeShadowFile = "applicability-merge-shadow.json"
)

func resolveApplicabilityMerge(configured string) string {
	raw := strings.TrimSpace(os.Getenv(ApplicabilityMergeEnv))
	if raw == "" {
		raw = strings.TrimSpace(configured)
	}
	switch strings.ToLower(raw) {
	case ApplicabilityMergeShadow:
		return ApplicabilityMergeShadow
	case ApplicabilityMergeOn:
		return ApplicabilityMergeOn
	default:
		return ApplicabilityMergeOff
	}
}

// LedgerShadowDiff records sanitized old-vs-new compact-text preservation
// counts for internal/ledger under applicability_merge=shadow.
type LedgerShadowDiff struct {
	UpdatedAt                   string `json:"updated_at,omitempty"`
	CompactsConditionsPreserved int    `json:"compacts_conditions_preserved"`
}

func updateLedgerShadowDiff(dir string, now time.Time, delta int) {
	if strings.TrimSpace(dir) == "" || delta <= 0 {
		return
	}
	path := filepath.Join(dir, ApplicabilityMergeShadowFile)
	root := map[string]json.RawMessage{}
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &root)
	}
	var cur LedgerShadowDiff
	if sec, ok := root["ledger"]; ok && len(sec) > 0 {
		_ = json.Unmarshal(sec, &cur)
	}
	cur.CompactsConditionsPreserved += delta
	ts := now.UTC().Format(time.RFC3339)
	cur.UpdatedAt = ts
	if curBytes, err := json.Marshal(cur); err == nil {
		root["ledger"] = curBytes
	}
	if tsBytes, err := json.Marshal(ts); err == nil {
		root["updated_at"] = tsBytes
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return
	}
	out = append(out, '\n')
	_ = writeLedgerFileAtomic0600(path, out)
}

func writeLedgerFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".applicability-merge-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// fullRuleWithException joins text and exception into a single-line canonical
// wording without blind rune truncation.
func fullRuleWithException(text, exception string) string {
	text = collapseWhitespace(text)
	exception = collapseWhitespace(exception)
	if text == "" {
		return exception
	}
	if exception == "" {
		return text
	}
	if strings.Contains(strings.ToLower(text), strings.ToLower(exception)) {
		return text
	}
	if hasHan(text) {
		return text + "（例外：" + exception + "）"
	}
	return text + " (Except: " + exception + ")"
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func hasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

var (
	enCondClauseRe = regexp.MustCompile(`(?i)^\s*(when|if|before|after|while|during|in|for|on|only|unless|except|until)\b[^,;:]{2,}`)
	zhCondClauseRe = regexp.MustCompile(`^\s*(当|在|如果|若|仅|除非|除|每次|凡|遇到|处理|修改|涉及)[^，,；;：:]{1,}`)
	camelOrCodeRe  = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9]*(?:[A-Z][a-z0-9]+|[_./:-][A-Za-z0-9]+)+\b`)
	enStopTokens   = map[string]bool{
		"the": true, "a": true, "an": true, "to": true, "of": true, "for": true,
		"in": true, "on": true, "at": true, "by": true, "with": true, "and": true,
		"or": true, "be": true, "is": true, "are": true, "may": true, "can": true,
		"when": true, "if": true, "before": true, "after": true, "while": true,
		"during": true, "only": true, "unless": true, "except": true, "until": true,
		"that": true, "this": true, "it": true, "its": true, "as": true, "than": true,
		"user": true, "asks": true, "sent": true, "first": true, "apply": true,
	}
)

// ensureConditionPreservingCompact validates a candidate compact_text against
// the rule's full text and exception so compact_text never loses conditions,
// scope qualifiers, or exceptions. If candidate drops any condition or
// exception, it returns fullRuleWithException(fullText, exception) and true
// (indicating a fallback/preservation adjustment).
func ensureConditionPreservingCompact(fullText, exception, candidate string) (string, bool) {
	full := fullRuleWithException(fullText, exception)
	cand := collapseWhitespace(candidate)
	if cand == "" {
		return full, full != ""
	}
	if full == "" {
		return cand, false
	}
	if !compactPreservesConditions(fullText, exception, cand) {
		return full, true
	}
	return cand, false
}

func compactPreservesConditions(fullText, exception, compact string) bool {
	fullNorm := strings.ToLower(collapseWhitespace(fullText))
	compNorm := strings.ToLower(collapseWhitespace(compact))
	if compNorm == "" {
		return false
	}
	// 1. Named scope/project/path identifiers in fullText (e.g. ProjectAlpha,
	//    foo_bar, config.json) must not be dropped from compact_text.
	for _, ident := range camelOrCodeRe.FindAllString(fullText, -1) {
		if !strings.Contains(compNorm, strings.ToLower(ident)) {
			return false
		}
	}
	// 2. Leading conditional/scope clause in fullText must remain represented.
	if clause := leadingConditionClause(fullText); clause != "" {
		if !clausePreservedIn(clause, compNorm) {
			return false
		}
	}
	// 3. Explicit exception must remain represented (both an exception cue or
	//    substantial content overlap with exception).
	if ex := strings.TrimSpace(exception); ex != "" {
		if !clausePreservedIn(ex, compNorm) {
			return false
		}
		if !hasExceptionCue(compNorm) && !strings.Contains(compNorm, strings.ToLower(collapseWhitespace(ex))) {
			return false
		}
	}
	// 4. If fullText carries an inline exception/unless clause, compact must too.
	if hasExceptionCue(fullNorm) && !hasExceptionCue(compNorm) {
		return false
	}
	return true
}

func leadingConditionClause(text string) string {
	text = collapseWhitespace(text)
	if m := enCondClauseRe.FindString(text); m != "" {
		return m
	}
	if m := zhCondClauseRe.FindString(text); m != "" {
		return m
	}
	return ""
}

func hasExceptionCue(lower string) bool {
	for _, cue := range []string{"except", "unless", "exempt", "bypass", "other than", "apart from", "例外", "除外", "除非", "豁免", "不适用于"} {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	return false
}

func clausePreservedIn(clause, targetLower string) bool {
	if hasHan(clause) {
		// Check 2-rune Han bigrams from clause.
		var han []rune
		for _, r := range clause {
			if unicode.Is(unicode.Han, r) {
				han = append(han, r)
			}
		}
		if len(han) >= 2 {
			hits := 0
			total := 0
			for i := 0; i+1 < len(han); i++ {
				bg := string(han[i : i+2])
				total++
				if strings.Contains(targetLower, bg) {
					hits++
				}
			}
			if total > 0 && hits == 0 {
				return false
			}
		}
	}
	toks := meaningfulWordTokens(clause)
	if len(toks) == 0 {
		return true
	}
	hits := 0
	for _, tok := range toks {
		if strings.Contains(targetLower, tok) {
			hits++
		}
	}
	need := 1
	if len(toks) >= 4 {
		need = 2
	}
	return hits >= need
}

func meaningfulWordTokens(s string) []string {
	var out []string
	seen := map[string]bool{}
	var cur []rune
	flush := func() {
		if len(cur) == 0 {
			return
		}
		w := strings.ToLower(string(cur))
		cur = cur[:0]
		if len(w) <= 1 && !unicode.IsDigit(rune(w[0])) {
			return
		}
		if enStopTokens[w] || seen[w] {
			return
		}
		seen[w] = true
		out = append(out, w)
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func ensureDeterministicCompactsScoped(s *State) int {
	n := 0
	for _, r := range s.Sorted(func(r *LedgerRule) bool {
		return r.MergedInto == "" && r.Status.StandingEligible() && !r.UserEdited && strings.TrimSpace(r.CompactText) == ""
	}) {
		if poles := compactPolesText(r.Poles); poles != "" {
			r.CompactText = poles
		} else {
			r.CompactText = fullRuleWithException(r.Text, r.Exception)
		}
		if r.CompactText != "" {
			n++
		}
	}
	return n
}
