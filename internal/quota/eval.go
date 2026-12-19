// Package quota reads a provider's remaining balance and rate-limit windows and
// keeps the last reading of each.
//
// A downstream declares how to ask in its quota block (config.QuotaCfg): one
// authenticated GET and a small closed path expression into the JSON reply. This
// package is the only place such a declaration becomes a number, so a vendor
// needs no Go code of its own.
//
// Two rules run through everything here:
//
//   - A provider that declares nothing is never asked, and never appears in a
//     reading. Unsupported looks exactly like absent, all the way to the UI.
//   - A failed read never surfaces as an error to the browser. The last good
//     reading stands for a grace period, and then the provider drops out of the
//     response entirely. There is no "unknown" state and no warning badge.
package quota

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"tresor/internal/config"
)

// EvalState says how a path's walk ended. The distinction between a value that
// is not there and a value that is explicitly null matters: an absent figure is
// one the vendor does not report and must be left out, while a null can carry a
// meaning (a null limit is an uncapped allowance).
type EvalState int

const (
	// Absent means the walk failed: a missing key, an index past the end of a
	// list, or a container of the wrong type. It is never an error.
	Absent EvalState = iota
	// Null means the walk succeeded and the leaf is JSON null.
	Null
	// Present means the walk found a value.
	Present
)

// Eval walks a parsed path through a decoded JSON reply.
//
// A pure-digit segment indexes a list when it meets one and is a key otherwise,
// so the same path shape works for os and os_release style replies. A bracket
// segment selects: where it meets a list it takes the first entry whose named
// field holds the token, which is how a reply that orders its buckets arbitrarily
// ("limits[]", "model_remains[]") is read without depending on that order.
func Eval(path config.ParsedQuotaPath, root any) (any, EvalState) {
	cur := root
	for i, seg := range path.Segments {
		var sel *config.QuotaSelect
		if i < len(path.Selects) {
			sel = path.Selects[i]
		}
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[seg]
			if !ok {
				return nil, Absent
			}
			cur = v
		case []any:
			idx, ok := listIndex(seg, len(node))
			if !ok {
				return nil, Absent
			}
			cur = node[idx]
		default:
			// A scalar in the middle of a path: there is nothing further to walk.
			return nil, Absent
		}
		// The selector filters whatever this segment reached. It only ever applies
		// to a list: met with an object or a scalar it has nothing to choose from,
		// and reading it as a key would make one segment mean two things depending
		// on the reply — exactly the ambiguity a closed grammar exists to avoid.
		if sel != nil {
			list, ok := cur.([]any)
			if !ok {
				return nil, Absent
			}
			entry, ok := selectEntry(list, *sel)
			if !ok {
				return nil, Absent
			}
			cur = entry
		}
	}
	if cur == nil {
		return nil, Null
	}
	return cur, Present
}

// selectEntry returns the first entry of a list whose sel.Field matches sel.Token.
//
// An entry that lacks the field, or whose value is a container, is skipped and the
// scan continues: a list of mixed buckets is normal, and the first entry carrying
// the field is the one the declaration asked for. No match at all is Absent, never
// an error.
func selectEntry(list []any, sel config.QuotaSelect) (any, bool) {
	for _, entry := range list {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		v, ok := obj[sel.Field]
		if !ok || v == nil {
			continue
		}
		if selectorMatches(v, sel.Token) {
			return entry, true
		}
	}
	return nil, false
}

// selectorMatches compares a reply value against the token written in the path.
//
// Both sides are compared as numbers when both read as numbers, and as trimmed
// strings otherwise. That covers "unit=3" against a JSON number and
// "model_name=general" against a JSON string with one rule, and tolerates a vendor
// that quotes a number ("unit":"3") — the same tolerance Number already shows
// amounts.
func selectorMatches(v any, token string) bool {
	if num, ok := Number(v); ok {
		if want, ok := Number(token); ok {
			return num == want
		}
		return false
	}
	s, ok := v.(string)
	if !ok {
		return false
	}
	return strings.TrimSpace(s) == strings.TrimSpace(token)
}

// EvalNumber reads a declaration's value as a number, applying the arithmetic an
// expression declares.
//
// The state rules are the ones Eval already keeps, extended to combined values:
// an operand that is not there makes the whole result Absent (a subtraction of an
// unknown is unknown), and a null operand is never read as zero — "not reported"
// and "explicitly zero" are different answers, and silently conflating them would
// report a balance the vendor never stated.
func EvalNumber(path config.ParsedQuotaPath, expr config.QuotaPath, root any) (float64, EvalState) {
	if expr.Op == "" {
		v, state := Eval(path, root)
		if state != Present {
			return 0, state
		}
		n, ok := Number(v)
		if !ok {
			return 0, Absent
		}
		return n, Present
	}

	var (
		total   float64
		present bool
		sawNull bool
	)
	for i, operand := range expr.Paths {
		parsed, err := config.ParseQuotaPath(operand)
		if err != nil {
			return 0, Absent
		}
		v, state := Eval(parsed, root)
		switch state {
		case Absent:
			return 0, Absent
		case Null:
			sawNull = true
			continue
		}
		n, ok := Number(v)
		if !ok {
			// A present but non-numeric operand is not a term; adding it as zero
			// would invent a figure.
			return 0, Absent
		}
		switch expr.Op {
		case config.QuotaOpMinus:
			if i == 0 {
				total = n
			} else {
				total -= n
			}
		case config.QuotaOpSum:
			total += math.Max(0, n)
		default:
			return 0, Absent
		}
		present = true
	}
	if present {
		return total, Present
	}
	if sawNull {
		return 0, Null
	}
	return 0, Absent
}

// listIndex reads a list index from a path segment, reporting whether it names a
// position the list actually has.
func listIndex(seg string, length int) (int, bool) {
	if seg == "" || len(seg) > 9 {
		return 0, false
	}
	for _, r := range seg {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(seg)
	if err != nil || n < 0 || n >= length {
		return 0, false
	}
	return n, true
}

// Number reads a value as a number, accepting a numeric string because vendors
// routinely quote amounts ("total_balance": "110.00").
func Number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		if f, err := n.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
		return 0, false
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

// Text reads a value as a string, for a balance a vendor reports as prose.
func Text(v any) (string, bool) {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s), true
	}
	return "", false
}

// Time reads a reset instant. Vendors report Unix seconds, Unix milliseconds, or
// an RFC 3339 string, and the three are told apart by magnitude: no plausible
// timestamp in seconds reaches 1e12.
func Time(v any) (time.Time, bool) {
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return time.Time{}, false
		}
		if parsed, err := time.Parse(time.RFC3339, s); err == nil {
			return parsed, true
		}
		// A numeric string still reads as an epoch.
		if f, ok := Number(s); ok {
			return epochTime(f)
		}
		return time.Time{}, false
	case float64, int, int64, json.Number:
		if f, ok := Number(t); ok {
			return epochTime(f)
		}
	}
	return time.Time{}, false
}

// epochTime converts a Unix timestamp in seconds or milliseconds.
func epochTime(n float64) (time.Time, bool) {
	if n <= 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return time.Time{}, false
	}
	if n >= 1e12 {
		return time.UnixMilli(int64(n)), true
	}
	return time.Unix(int64(n), 0), true
}

// Sum is the small amount of arithmetic the declaration language cannot express:
// several windows share one allowance, and the figure that matters is the
// tightest of them. A nil slice means no window could be read.
func maxUsed(values []float64) float64 {
	best, found := 0.0, false
	for _, v := range values {
		if !found || v > best {
			best, found = v, true
		}
	}
	return best
}
