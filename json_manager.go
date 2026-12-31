package jid

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	simplejson "github.com/bitly/go-simplejson"
	jsoniter "github.com/json-iterator/go"
	jmespath "github.com/jmespath/go-jmespath"
	"github.com/pkg/errors"
	"io"
)

var fastjson = jsoniter.ConfigCompatibleWithStandardLibrary

// Hot-path regexes, compiled once at package init. These run on every
// keystroke via isJMESPathQuery / getFilteredDataLegacy / getItem.
var (
	reJMESFuncCall      = regexp.MustCompile(`[a-z_]+\(`)
	reOpenBracketSuffix = regexp.MustCompile(`\[[0-9]*$`)
	reArrayIndex        = regexp.MustCompile(`\[([0-9]+)\]`)
)

// fdKey identifies one GetFilteredData computation. origin/originData are
// write-once (set in NewJsonManager), so results are pure functions of this key.
type fdKey struct {
	qs      string
	confirm bool
}

// fdResult caches one GetFilteredData result. The cached json is only ever
// read (Array/Map/GetIndex/Interface) and the slices are only reassigned,
// never mutated in place, by all callers — so returning the same values
// repeatedly is safe.
type fdResult struct {
	json       *simplejson.Json
	suggestion []string
	candidates []string
	err        error
}

type evalEntry struct {
	json *simplejson.Json
	err  error
}

// evalCacheMax bounds the per-keystroke JMESPath evaluation cache; when
// exceeded the whole map is dropped and rebuilt.
const evalCacheMax = 64

type JsonManager struct {
	current    *simplejson.Json
	origin     *simplejson.Json
	originData interface{}
	suggestion *Suggestion
	// Single-entry memo for GetFilteredData/GetPretty. The TUI calls them
	// once per frame with an unchanged query while scrolling or cycling
	// candidates. Single-goroutine access only (termbox event loop).
	lastFDKey     fdKey
	lastFD        *fdResult // nil = no cached entry
	lastPretty    string    // MarshalIndent output for lastFDKey
	lastPrettyErr error
	lastPrettyOK  bool
	// evalCache memoizes evalJMESPath results: one keystroke can evaluate
	// the same expression several times (base expr, rewrites, suggestions).
	// Scoped to a single GetFilteredData computation — cleared on every
	// cache miss there — so result trees don't outlive the frame that
	// produced them.
	evalCache map[string]evalEntry
}

func NewJsonManager(reader io.Reader) (*JsonManager, error) {
	buf, err := io.ReadAll(reader)

	if err != nil {
		return nil, errors.Wrap(err, "invalid data")
	}

	j, err2 := simplejson.NewJson(buf)

	if err2 != nil {
		return nil, errors.Wrap(err2, "invalid json format")
	}

	var originData interface{}
	if err3 := json.Unmarshal(buf, &originData); err3 != nil {
		return nil, errors.Wrap(err3, "invalid json format")
	}

	jm := &JsonManager{
		origin:     j,
		current:    j,
		originData: originData,
		suggestion: NewSuggestion(),
	}

	return jm, nil
}

func (jm *JsonManager) Get(q QueryInterface, confirm bool) (string, []string, []string, error) {
	j, suggestion, candidates, _ := jm.GetFilteredData(q, confirm)

	data, enc_err := fastjson.Marshal(j.Interface())
	if enc_err != nil {
		return "", []string{"", ""}, []string{"", ""}, errors.Wrap(enc_err, "failure json encode")
	}

	return string(data), suggestion, candidates, nil
}

func (jm *JsonManager) GetPretty(q QueryInterface, confirm bool) (string, []string, []string, error) {
	key := fdKey{q.StringGet(), confirm}
	j, suggestion, candidates, _ := jm.GetFilteredData(q, confirm)
	if jm.lastPrettyOK && jm.lastFDKey == key {
		if jm.lastPrettyErr != nil {
			return "", []string{"", ""}, []string{"", ""}, jm.lastPrettyErr
		}
		return jm.lastPretty, suggestion, candidates, nil
	}
	s, err := fastjson.MarshalIndent(j.Interface(), "", "  ")
	if err != nil {
		wrapped := errors.Wrap(err, "failure json encode")
		if jm.lastFD != nil && jm.lastFDKey == key {
			jm.lastPretty, jm.lastPrettyErr, jm.lastPrettyOK = "", wrapped, true
		}
		return "", []string{"", ""}, []string{"", ""}, wrapped
	}
	if jm.lastFD != nil && jm.lastFDKey == key {
		jm.lastPretty, jm.lastPrettyErr, jm.lastPrettyOK = string(s), nil, true
	}
	return string(s), suggestion, candidates, nil
}

// isJMESPathQuery returns true when the query contains JMESPath-specific syntax
// that goes beyond the simple dot/bracket path notation jid already supports.
// Specifically: pipe expressions, wildcard projections, filter expressions,
// function calls, multi-select hashes, or bare @ references.
func isJMESPathQuery(qs string) bool {
	inner := strings.TrimPrefix(qs, ".")
	// pipe: "|" (with or without surrounding spaces)
	if strings.Contains(inner, "|") {
		return true
	}
	// wildcard array projection [*] or .*
	if strings.Contains(inner, "[*]") || strings.Contains(inner, ".*") {
		return true
	}
	// filter expression [?
	if strings.Contains(inner, "[?") {
		return true
	}
	// function call: word(
	if reJMESFuncCall.MatchString(inner) {
		return true
	}
	// multi-select hash or bare @ reference
	if strings.ContainsAny(inner, "@{}") {
		return true
	}
	return false
}

// Match only the leading dot path. A pipe, filter, function call or literal
// ends the path, so [""] inside JMESPath data keeps its original meaning.
var rePathStep = regexp.MustCompile(`^(?:[\w.*]+|\[(?:[0-9]+|\*|"")\]|"(?:[^"\\]|\\.)*"|\\"[^"\\]*\\")`)

func normalizeEmptyKeyPath(qs string) string {
	if !strings.Contains(qs, emptyKey) {
		return qs
	}
	var path strings.Builder
	rest := strings.TrimPrefix(qs, ".")
	changed := false
	for {
		step := rePathStep.FindString(rest)
		if step == "" {
			break
		}
		switch {
		// Keep explicit JMESPath multiselect lists such as items[*].[""].
		case step == emptyKey && !strings.HasSuffix(path.String(), "."):
			if path.Len() > 0 {
				path.WriteByte('.')
			}
			path.WriteString(`""`)
			changed = true
		case strings.HasPrefix(step, `\"`):
			path.WriteString(strconv.Quote(step[2 : len(step)-2]))
		default:
			path.WriteString(step)
		}
		rest = rest[len(step):]
	}
	if !changed {
		return qs
	}
	return "." + path.String() + rest
}

// jmespathExprFromQuery converts jid's leading-dot query string to a JMESPath expression.
// "."              -> "@"
// ".foo.bar"       -> "foo.bar"
// ". | keys(@)"    -> "keys(@)"   (root + pipe → just the function)
// ".foo | keys(@)" -> "foo | keys(@)"
// ".[0]|keys(@)"   -> "[0]|keys(@)"
func jmespathExprFromQuery(qs string) string {
	expr := strings.TrimPrefix(qs, ".")
	if expr == "" {
		return "@"
	}
	// ". | func" becomes " | func" after TrimPrefix — strip the leading " | "
	if strings.HasPrefix(expr, " | ") {
		return expr[3:]
	}
	// ".|func" after TrimPrefix — strip leading "|"
	if strings.HasPrefix(expr, "|") {
		return strings.TrimPrefix(expr[1:], " ")
	}
	return expr
}

// evalJMESPath evaluates a JMESPath expression against the raw JSON data and
// returns the result as a *simplejson.Json.
func (jm *JsonManager) evalJMESPath(expr string) (*simplejson.Json, error) {
	if e, ok := jm.evalCache[expr]; ok {
		return e.json, e.err
	}
	j, err := jm.evalJMESPathUncached(expr)
	// Errors are cached too: evaluation is deterministic on the immutable
	// originData. Drop the whole map when it grows past the bound.
	if len(jm.evalCache) >= evalCacheMax {
		jm.evalCache = nil
	}
	if jm.evalCache == nil {
		jm.evalCache = make(map[string]evalEntry)
	}
	jm.evalCache[expr] = evalEntry{j, err}
	return j, err
}

func (jm *JsonManager) evalJMESPathUncached(expr string) (*simplejson.Json, error) {
	result, err := jmespath.Search(expr, jm.originData)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return simplejson.NewJson(b)
}

// evalBaseExpr evaluates expr like evalJMESPath but transparently rewrites
// wildcard-projection + numeric-index patterns (e.g. "foo[*].bar[0]") to
// pipe form ("foo[*].bar | [0]") when the direct evaluation returns an empty
// array. This matches the same fix applied in getFilteredDataJMESPath.
func (jm *JsonManager) evalBaseExpr(expr string) (*simplejson.Json, error) {
	result, err := jm.evalJMESPath(expr)
	// Apply wildcard+index rewrite both when eval errors (e.g. "foo[*].bar[0] | keys(@)"
	// where keys fails on []) and when it returns an empty array (e.g. "foo[*].bar[0]").
	needRewrite := err != nil
	if err == nil {
		if arr, arrErr := result.Array(); arrErr == nil && len(arr) == 0 {
			needRewrite = true
		}
	}
	if needRewrite {
		if m := reWildcardIndexed.FindStringSubmatch(expr); m != nil {
			pipeExpr := m[1] + " | [" + m[2] + "]" + m[3]
			if pipeResult, perr := jm.evalJMESPath(pipeExpr); perr == nil {
				return pipeResult, nil
			}
		}
	}
	return result, err
}

// reWildcardFieldTyping matches a JMESPath expression where the user is typing
// a field name after a wildcard projection, e.g. "foo[*].partial".
// Group 1: base expression (e.g. "foo[*]"), Group 2: partial field name (may be empty).
var reWildcardFieldTyping = regexp.MustCompile(`^(.*\[\*\])\.(\w*)$`)

// reWildcardIndexed matches a wildcard projection expression that contains a
// numeric index after the wildcard, e.g. "foo[*].bar[0]" or "foo[*].bar[0].name".
// In JMESPath, [N] within a projection applies to each element rather than the
// projected array.  The fix is to rewrite as "foo[*].bar | [0]" (or
// "foo[*].bar | [0].name") so [N] indexes the whole projected array.
// Group 1: expression before [N], Group 2: index digit(s), Group 3: path after [N].
var reWildcardIndexed = regexp.MustCompile(`^(.*\[\*\].*?)\[(\d+)\](.*)`)

// lastPipeIndex returns the index of the last `|` character in s,
// ignoring `|` inside filter expressions `[?...]`.
func lastPipeIndex(s string) int {
	return strings.LastIndex(s, "|")
}

// baseExprBeforePipe returns the JMESPath expression that precedes the last
// `|` (with or without surrounding spaces) in the query.
// Returns "@" if the base is the root (".").
// Returns "" if there is no pipe at all.
func baseExprBeforePipe(qs string) (string, bool) {
	inner := strings.TrimPrefix(qs, ".")
	idx := lastPipeIndex(inner)
	if idx < 0 {
		return "", false
	}
	base := strings.TrimRight(inner[:idx], " ")
	if base == "" {
		return "@", true // root
	}
	return base, true
}

// pipeSuffix returns everything after the last `|` in the query (spaces trimmed).
func pipeSuffix(qs string) string {
	inner := strings.TrimPrefix(qs, ".")
	if idx := lastPipeIndex(inner); idx >= 0 {
		return strings.TrimPrefix(inner[idx+1:], " ")
	}
	return ""
}


func (jm *JsonManager) GetFilteredData(q QueryInterface, confirm bool) (*simplejson.Json, []string, []string, error) {
	qs := q.StringGet()

	key := fdKey{qs, confirm}
	if jm.lastFD != nil && jm.lastFDKey == key {
		r := jm.lastFD
		return r.json, r.suggestion, r.candidates, r.err
	}

	// The query changed: release eval results kept for the previous one.
	// All evalJMESPath calls happen inside the computation below, so this
	// keeps the cache scoped to deduplicating within one filtering pass.
	jm.evalCache = nil

	var r fdResult
	if isJMESPathQuery(qs) {
		r.json, r.suggestion, r.candidates, r.err = jm.getFilteredDataJMESPath(qs, confirm)
	} else {
		r.json, r.suggestion, r.candidates, r.err = jm.getFilteredDataLegacy(q, confirm)
	}
	jm.lastFDKey, jm.lastFD, jm.lastPrettyOK = key, &r, false
	return r.json, r.suggestion, r.candidates, r.err
}

// isFunctionTypingMode returns true when the user appears to be mid-typing a
// JMESPath function name after a pipe: the suffix after " | " contains only
// identifier characters and no opening parenthesis yet.
func isFunctionTypingMode(qs string) bool {
	_, hasPipe := baseExprBeforePipe(qs)
	if !hasPipe {
		return false
	}
	suffix := pipeSuffix(qs)
	// Empty suffix means user just typed "|" and is about to enter a function name.
	// Return true as long as "(" hasn't appeared yet (function call not yet completed).
	return !strings.Contains(suffix, "(")
}

// ampFieldCandidates returns the base result with field candidates for &partial completion.
func (jm *JsonManager) ampFieldCandidates(baseExpr, partial string) (*simplejson.Json, []string, []string, error) {
	var baseResult *simplejson.Json
	if baseExpr == "@" {
		baseResult = jm.origin
	} else {
		var berr error
		baseResult, berr = jm.evalBaseExpr(baseExpr)
		if berr != nil {
			baseResult = jm.origin
		}
	}
	// For array base, use first element's keys
	el := baseResult
	if arr, arrErr := baseResult.Array(); arrErr == nil && len(arr) > 0 {
		el = baseResult.GetIndex(0)
	}
	fieldCandidates := jm.suggestion.GetCandidateKeys(el, partial)
	// If no candidates match (e.g. partial is placeholder text like "field"),
	// fall back to showing all keys.
	if len(fieldCandidates) == 0 {
		fieldCandidates = jm.suggestion.GetCandidateKeys(el, "")
	}
	// Don't emit a green inline hint: the cursor sits inside "&partial)" so any
	// suffix hint would appear after ")" and confuse the display. The candidate
	// list already shows all options.
	return baseResult, []string{"", ""}, fieldCandidates, nil
}

// ampFieldPartial detects when the user is typing a field name after `&` inside
// a function argument (e.g. "sort_by(@, &na" → partial="na", ok=true).
// Returns the partial identifier and true if the pattern is detected.
func ampFieldPartial(suffix string) (string, bool) {
	parenIdx := strings.Index(suffix, "(")
	if parenIdx < 0 {
		return "", false
	}
	ampIdx := strings.LastIndex(suffix, "&")
	if ampIdx < 0 || ampIdx < parenIdx {
		return "", false
	}
	partial := suffix[ampIdx+1:]
	// Strip trailing ) which may be present when the function template is already inserted
	partial = strings.TrimRight(partial, ")")
	// partial must contain only identifier characters (letters, digits, underscore)
	for _, ch := range partial {
		if ch != '_' && !('a' <= ch && ch <= 'z') && !('A' <= ch && ch <= 'Z') && !('0' <= ch && ch <= '9') {
			return "", false
		}
	}
	return partial, true
}

// getFilteredDataJMESPath handles queries that contain JMESPath-specific syntax.
func (jm *JsonManager) getFilteredDataJMESPath(qs string, confirm bool) (*simplejson.Json, []string, []string, error) {
	qs = normalizeEmptyKeyPath(qs)
	expr := jmespathExprFromQuery(qs)

	// If the user is mid-typing a function name after a pipe, don't evaluate
	// the (incomplete) expression. Show the base result and function suggestions.
	if isFunctionTypingMode(qs) {
		baseExpr, hasPipe := baseExprBeforePipe(qs)
		suffix := pipeSuffix(qs)
		if hasPipe {
			var baseResult *simplejson.Json
			if baseExpr == "@" {
				baseResult = jm.origin
			} else {
				var berr error
				baseResult, berr = jm.evalBaseExpr(baseExpr)
				if berr != nil {
					baseResult = jm.origin
				}
			}
			// When suffix is non-empty, prefer field candidates from the base object.
			if suffix != "" {
				fieldCandidates := jm.suggestion.GetCandidateKeys(baseResult, suffix)
				if len(fieldCandidates) > 0 {
					fieldSuggest := jm.suggestion.Get(baseResult, suffix)
					return baseResult, fieldSuggest, fieldCandidates, nil
				}
			}
			baseType := jm.suggestion.GetCurrentType(baseResult)
			fnCandidates := jm.suggestion.GetFunctionCandidatesFiltered(suffix, baseType)
			fnSuggest := jm.suggestion.GetFunctionSuggestionFiltered(suffix, baseType)
			return baseResult, fnSuggest, fnCandidates, nil
		}
	}

	// Try evaluating the full expression first.
	result, err := jm.evalJMESPath(expr)
	if err != nil {
		// The expression may contain a wildcard+index pattern whose [N] was
		// applied to each projected element instead of the array
		// (e.g. "foo[*].bar[0] | keys(@)"). Rewrite to pipe form and retry.
		if m := reWildcardIndexed.FindStringSubmatch(expr); m != nil {
			pipeExpr := m[1] + " | [" + m[2] + "]" + m[3]
			if pipeResult, perr := jm.evalJMESPath(pipeExpr); perr == nil {
				result = pipeResult
				err = nil
			}
		}
	}
	if err == nil {
		// For array results: wildcard projections ([*] or .*) produce an array of
		// objects; suggest element field keys so the user can type ".fieldname".
		if arr, arrErr := result.Array(); arrErr == nil {
			// When the query contains a wildcard ([*] or .*), the result is a
			// projection. If elements are objects, suggest their field keys so the
			// user can continue with ".fieldname" rather than "[0]".
			isWildcardExpr := strings.HasSuffix(expr, "[*]") || strings.HasSuffix(expr, ".*")
			if isWildcardExpr && len(arr) > 0 {
				firstEl := result.GetIndex(0)
				if candidateKeys := getCurrentKeys(firstEl); len(candidateKeys) > 0 {
					fieldSuggest := jm.suggestion.Get(firstEl, "")
					return result, fieldSuggest, candidateKeys, nil
				}
			}
			// Empty array may mean the user is typing a partial field name after a
			// wildcard projection (e.g. "game_indices[*].v"). JMESPath silently drops
			// null-projected values, so the result is []. Detect this and switch to
			// field-completion mode using the base wildcard expression.
			if len(arr) == 0 {
				// wildcard projection + numeric index (e.g. "foo[*].bar[0]" or
				// "foo[*].bar[0].name"): JMESPath applies [N] to each projected
				// element, not the array. Re-evaluate with pipe so [N] indexes
				// the whole projected array: "foo[*].bar | [0]" or "foo[*].bar | [0].name".
				if m := reWildcardIndexed.FindStringSubmatch(expr); m != nil {
					pipeExpr := m[1] + " | [" + m[2] + "]" + m[3]
					if pipeResult, perr := jm.evalJMESPath(pipeExpr); perr == nil {
						if candidateKeys := getCurrentKeys(pipeResult); len(candidateKeys) > 0 {
							fieldSuggest := jm.suggestion.Get(pipeResult, "")
							return pipeResult, fieldSuggest, candidateKeys, nil
						}
						pSuggest := jm.suggestion.Get(pipeResult, "")
						return pipeResult, pSuggest, []string{}, nil
					}
				}
				if m := reWildcardFieldTyping.FindStringSubmatch(expr); m != nil {
					baseExpr, partial := m[1], m[2]
					if baseResult, berr := jm.evalBaseExpr(baseExpr); berr == nil {
						if baseArr, bArrErr := baseResult.Array(); bArrErr == nil && len(baseArr) > 0 {
							firstEl := baseResult.GetIndex(0)
							fieldCandidates := jm.suggestion.GetCandidateKeys(firstEl, partial)
							// Only switch to field-completion mode if there are matching
							// candidates. If the partial doesn't match any field, fall
							// through and show the actual empty-array result.
							if len(fieldCandidates) > 0 || partial == "" {
								fieldSuggest := jm.suggestion.Get(firstEl, partial)
								return baseResult, fieldSuggest, fieldCandidates, nil
							}
						}
					}
				}
				// Empty array with no field-completion match: show result without
				// an index suggestion (appending [0] to an empty projection misleads).
				return result, []string{"", ""}, []string{}, nil
			}
			suggest := jm.suggestion.Get(result, "")
			return result, suggest, []string{}, nil
		}
		// Null result: may be &partial with a non-existent field (e.g. max_by(@, &field)).
		// Detect &partial pattern and show field candidates instead.
		// Skip this fallback when confirm=true so that a confirmed expression that
		// genuinely returns null (e.g. max_by(@, &missing)) produces null output.
		if result.Interface() == nil && !confirm {
			if baseExpr2, hasPipe2 := baseExprBeforePipe(qs); hasPipe2 {
				suffix2 := pipeSuffix(qs)
				if partial, ok := ampFieldPartial(suffix2); ok {
					return jm.ampFieldCandidates(baseExpr2, partial)
				}
			}
		}
		// Map (object) result: suggest field keys so the user can keep digging.
		if candidateKeys := getCurrentKeys(result); len(candidateKeys) > 0 {
			fieldSuggest := jm.suggestion.Get(result, "")
			return result, fieldSuggest, candidateKeys, nil
		}
		return result, []string{"", ""}, []string{}, nil
	}

	// Expression is incomplete (parse error).
	// When confirming (user pressed Enter), do not fall back to base-result recovery;
	// return the error so the caller can display it correctly.
	if confirm {
		return jm.origin, []string{"", ""}, []string{}, err
	}

	// Check whether the user is typing after a pipe.
	baseExpr, hasPipe := baseExprBeforePipe(qs)
	suffix := pipeSuffix(qs)

	if hasPipe {
		// Suffix ends with ".": user typed a dot to start field navigation after a
		// complete pipe expression (e.g. ". | to_array(@)[0]."). Try evaluating the
		// expression without the trailing dot and offer its field candidates.
		if strings.HasSuffix(suffix, ".") {
			exprWithoutDot := strings.TrimSuffix(expr, ".")
			if tempResult, berr := jm.evalJMESPath(exprWithoutDot); berr == nil {
				if candidateKeys := getCurrentKeys(tempResult); len(candidateKeys) > 0 {
					fieldSuggest := jm.suggestion.Get(tempResult, "")
					return tempResult, fieldSuggest, candidateKeys, nil
				}
				if arr2, arrErr2 := tempResult.Array(); arrErr2 == nil && len(arr2) > 0 {
					firstEl := tempResult.GetIndex(0)
					if candidateKeys := getCurrentKeys(firstEl); len(candidateKeys) > 0 {
						fieldSuggest := jm.suggestion.Get(firstEl, "")
						return tempResult, fieldSuggest, candidateKeys, nil
					}
				}
			}
		}

		// Show the result of the base expression while the user types the function.
		var baseResult *simplejson.Json
		if baseExpr == "@" {
			baseResult = jm.origin
		} else {
			var berr error
			baseResult, berr = jm.evalBaseExpr(baseExpr)
			if berr != nil {
				baseResult = jm.origin
			}
		}
		// Detect &partial pattern in function argument (e.g. "sort_by(@, &ba").
		// Skip when confirm=true so that a confirmed query returns its actual result.
		if !confirm {
			if partial, ok := ampFieldPartial(suffix); ok {
				return jm.ampFieldCandidates(baseExpr, partial)
			}
		}

		// Provide function-name candidates matching the typed suffix.
		baseType := jm.suggestion.GetCurrentType(baseResult)
		fnCandidates := jm.suggestion.GetFunctionCandidatesFiltered(suffix, baseType)
		fnSuggest := jm.suggestion.GetFunctionSuggestionFiltered(suffix, baseType)
		return baseResult, fnSuggest, fnCandidates, nil
	}

	// No pipe. Check if the user typed a trailing "." to start field navigation
	// after a wildcard or index expression (e.g. "game_indices[*].").
	// Strip the dot, re-evaluate, and offer field candidates from the result.
	if strings.HasSuffix(expr, ".") {
		baseExpr := strings.TrimSuffix(expr, ".")
		if baseResult, berr := jm.evalBaseExpr(baseExpr); berr == nil {
			// Array-of-objects: suggest element field keys (wildcard projection).
			if arr, arrErr := baseResult.Array(); arrErr == nil && len(arr) > 0 {
				firstEl := baseResult.GetIndex(0)
				if candidateKeys := getCurrentKeys(firstEl); len(candidateKeys) > 0 {
					fieldSuggest := jm.suggestion.Get(firstEl, "")
					return baseResult, fieldSuggest, candidateKeys, nil
				}
			}
			// Plain object: suggest its keys.
			if candidateKeys := getCurrentKeys(baseResult); len(candidateKeys) > 0 {
				fieldSuggest := jm.suggestion.Get(baseResult, "")
				return baseResult, fieldSuggest, candidateKeys, nil
			}
		}
	}

	// Expression is partially typed but invalid – fall back to origin.
	return jm.origin, []string{"", ""}, []string{}, nil
}

// getFilteredDataLegacy navigates dot paths and bracket subscripts.
func (jm *JsonManager) getFilteredDataLegacy(q QueryInterface, confirm bool) (*simplejson.Json, []string, []string, error) {
	json := jm.origin

	lastKeyword := q.StringGetLastKeyword()
	keywords := q.StringGetKeywords()

	idx := 0
	if l := len(keywords); l == 0 {
		return json, []string{"", ""}, []string{}, nil
	} else if l > 0 {
		idx = l - 1
	}
	for _, keyword := range keywords[0:idx] {
		json, _ = getItem(json, keyword)
	}
	// Match the explicit subscript literally. As a regex, [""] would match
	// any key beginning with a quote.
	if lastKeyword == emptyKey {
		value, _ := getItem(json, lastKeyword)
		return jm.selectedField(value)
	}
	if lastKeyword != "" && strings.HasPrefix(emptyKey, lastKeyword) {
		if _, ok := json.CheckGet(""); ok {
			return json, []string{emptyKey[len(lastKeyword):], emptyKey}, []string{emptyKey}, nil
		}
	}

	suggest, candidateKeys := jm.legacySuggestions(json, lastKeyword)
	// hash
	if len(reOpenBracketSuffix.FindString(lastKeyword)) < 1 {
		candidateNum := len(candidateKeys)
		if j, exist := getItem(json, lastKeyword); exist && (confirm || candidateNum == 1) {
			return jm.selectedField(j)
		} else if candidateNum < 1 {
			json = j
			suggest, _ = jm.legacySuggestions(json, "")
		}
	}
	return json, suggest, candidateKeys, nil
}

func (jm *JsonManager) legacySuggestions(json *simplejson.Json, keyword string) ([]string, []string) {
	keys := jm.suggestion.GetCandidateKeys(json, keyword)
	if len(keys) == 0 {
		return jm.suggestion.Get(json, keyword), keys
	}
	// In a dot path [""] selects the empty key, so the literal name [""]
	// cannot be offered under the same spelling.
	for i, key := range keys {
		if key == emptyKey {
			keys = append(keys[:i], keys[i+1:]...)
			break
		}
	}
	if keyword == "" && len(keys) > 0 && keys[0] == "" {
		keys[0] = emptyKey
	}
	return fieldSuggestion(keyword, keys), keys
}

func (jm *JsonManager) selectedField(value *simplejson.Json) (*simplejson.Json, []string, []string, error) {
	suggest := []string{"", ""}
	if _, err := value.Array(); err == nil {
		suggest = jm.suggestion.Get(value, "")
	}
	return value, suggest, []string{}, nil
}

func (jm *JsonManager) GetCandidateKeys(q QueryInterface) []string {
	return jm.suggestion.GetCandidateKeys(jm.current, q.StringGetLastKeyword())
}

func getItem(json *simplejson.Json, s string) (*simplejson.Json, bool) {
	var result *simplejson.Json
	var exist bool

	matches := reArrayIndex.FindStringSubmatch(s)

	if s == "" {
		return json, false
	}

	if s == emptyKey {
		s = ""
	}

	// Query include [
	if len(matches) > 0 {
		index, _ := strconv.Atoi(matches[1])
		if a, err := json.Array(); err != nil {
			exist = false
		} else if len(a) < index {
			exist = false
		}
		result = json.GetIndex(index)
	} else {
		result, exist = json.CheckGet(s)
		if result == nil {
			result = &simplejson.Json{}
		}
	}
	return result, exist
}

func isEmptyJson(j *simplejson.Json) bool {
	switch j.Interface().(type) {
	case nil:
		return true
	default:
		return false
	}
}
