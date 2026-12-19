package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"gopkg.in/yaml.v3"

	"tresor/internal/proxy"
)

// QuotaCfg declares how one authenticated GET reads a provider's remaining
// balance and rate-limit windows.
//
// It carries no credential of its own: the request uses the downstream's
// existing auth block (an API key, or an OAuth token resolved at fetch time),
// exactly as fetching a model list does. A provider that cannot be read this way
// simply has no quota block, and Tresor then shows nothing about its allowance —
// no error, no warning, no empty card.
//
// Resolution happens in internal/quota; this type only declares what to ask and
// where in the reply to look.
type QuotaCfg struct {
	// URL is the quota endpoint: either an absolute http(s) URL, or a
	// root-relative path ("/api/user/self") resolved against the origin of the
	// downstream's effective base URL. The relative form keeps a region install
	// on its own host.
	URL string `yaml:"url,omitempty" json:"url,omitempty"`

	// Balance names the remaining balance in the reply. Empty means the provider
	// reports windows only.
	Balance QuotaPath `yaml:"balance,omitempty" json:"balance,omitempty"`

	// Currency labels a monetary balance ("CNY", "USD"), shown with its sign.
	Currency string `yaml:"currency,omitempty" json:"currency,omitempty"`

	// Scale divides the resolved balance before display. It exists because some
	// relays quote quota in their own units (a new-api relay counts 1 unit as
	// 500000 of a dollar); the divisor is a constant and never an expression, so
	// the path grammar stays closed.
	Scale float64 `yaml:"scale,omitempty" json:"scale,omitempty"`

	// Windows are rolling allowances shown as meters.
	Windows []QuotaWindowCfg `yaml:"windows,omitempty" json:"windows,omitempty"`
}

// QuotaWindowCfg is one rolling allowance of a provider's plan.
type QuotaWindowCfg struct {
	// Name is the window's label: "5h", "week", "video / day".
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
	// Used names how much of the window is spent. For a percentage window it is
	// 0-100 points; for an amount window it is the count used.
	Used QuotaPath `yaml:"used,omitempty" json:"used,omitempty"`
	// Limit is an amount window's total ("4 / 5 videos"). Optional; a null at
	// this path means the allowance is uncapped.
	Limit QuotaPath `yaml:"limit,omitempty" json:"limit,omitempty"`
	// ResetsAt names when the window starts again: Unix seconds, Unix
	// milliseconds, or an RFC 3339 string.
	ResetsAt QuotaPath `yaml:"resets_at,omitempty" json:"resets_at,omitempty"`
	// Invert says the vendor reports what is LEFT rather than what is used, so
	// the share spent is 100 minus the reading (percent) or limit minus the
	// reading (amount).
	Invert bool `yaml:"invert,omitempty" json:"invert,omitempty"`
	// Unit labels an amount window's count: "requests", "videos".
	Unit string `yaml:"unit,omitempty" json:"unit,omitempty"`
}

// QuotaPath is one closed path expression: a dotted route into a JSON reply,
// optionally marked as money ("$") or a percentage ("%").
//
//	balance_infos.0.total_balance     a bare number, or a string holding one
//	$data.balance                     money, rendered with its currency sign
//	current_interval_used_percent%    0-100 percentage points
//	data.limits[unit=3].percentage%   the entry of limits[] whose unit is 3
//
// The grammar stays small and closed on purpose: no functions, no wildcards, no
// precedence, no recursion. That keeps the cost O(segments), leaves no parser to
// get wrong, and — the reason that matters most — keeps it small enough for a
// second implementation to mirror exactly. The publishing tool validates recipes
// with its own copy of these rules, and the two have drifted before.
//
// Two shapes exist, and only two:
//
//   - the string above, whose bracket segment selects one entry of a list by one
//     of its own fields (see parseQuotaSegment);
//   - an object {op, paths}, which combines whole paths. It is a separate shape
//     rather than a string operator because "-" is already a legal character
//     inside a key ("some-key.field_name"), so an operator spelled into the path
//     would need a chunk of the key charset to be sacrificed to disambiguate it.
//
// Both are checked at declaration time by Validate and evaluated at fetch time in
// internal/quota. Neither can evaluate an arbitrary expression.
type QuotaPath struct {
	// Text is the plain path, set for the string shape.
	Text string `yaml:"path,omitempty" json:"path,omitempty"`
	// Op is the arithmetic operation combining Paths: "" (a plain path), "sum" or
	// "minus".
	Op string `yaml:"op,omitempty" json:"op,omitempty"`
	// Paths are the operands of Op, each a plain path with no marker and no
	// expression of its own.
	Paths []string `yaml:"paths,omitempty" json:"paths,omitempty"`
}

// The arithmetic operations a QuotaPath may combine paths with.
const (
	// QuotaOpSum adds its operands, flooring each at zero. The flooring matches
	// what vendors report for a credit pool: a negative component means that part
	// of the pool is spent, not that the others owe it.
	QuotaOpSum = "sum"
	// QuotaOpMinus subtracts every later operand from the first. It does not
	// floor, so an account in debt reads negative rather than as zero.
	QuotaOpMinus = "minus"
)

// IsExpr reports whether the path combines other paths rather than naming one.
func (p QuotaPath) IsExpr() bool { return p.Op != "" }

// String is the plain path, or "" for an expression.
func (p QuotaPath) String() string { return p.Text }

// UnmarshalYAML accepts either a scalar (a plain path) or a mapping {op, paths},
// the same way HeaderValue does.
func (p *QuotaPath) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		*p = QuotaPath{Text: s}
		return nil
	case yaml.MappingNode:
		type plain QuotaPath
		var v plain
		if err := node.Decode(&v); err != nil {
			return err
		}
		*p = QuotaPath(v)
		return nil
	default:
		return fmt.Errorf("a quota path must be a string or {op, paths}, got %s", yamlKindName(node.Kind))
	}
}

// UnmarshalJSON mirrors UnmarshalYAML, so a declaration stored by an older build
// as a plain string still decodes.
func (p *QuotaPath) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		*p = QuotaPath{}
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*p = QuotaPath{Text: s}
		return nil
	}
	type plain QuotaPath
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*p = QuotaPath(v)
	return nil
}

// MarshalYAML writes the string shape back as a scalar, so a declaration that
// used it keeps its compact form in the exported config.
func (p QuotaPath) MarshalYAML() (any, error) {
	if !p.IsExpr() {
		return p.Text, nil
	}
	type plain QuotaPath
	return plain(p), nil
}

// MarshalJSON mirrors MarshalYAML.
func (p QuotaPath) MarshalJSON() ([]byte, error) {
	if !p.IsExpr() {
		return json.Marshal(p.Text)
	}
	type plain QuotaPath
	return json.Marshal(plain(p))
}

// QuotaPathKind is how a parsed path's value is read and shown.
type QuotaPathKind int

const (
	// QuotaPlain is a bare number (or a string passed through as-is).
	QuotaPlain QuotaPathKind = iota
	// QuotaCurrency is money, marked with a leading "$".
	QuotaCurrency
	// QuotaPercent is a share in percentage points, 0-100, marked with a
	// trailing "%". Note this is points, not a 0-1 fraction.
	QuotaPercent
	// QuotaFraction is a share as a 0-1 ratio, marked with a trailing "%%", which
	// is how a vendor states it when it names the field a "ratio" (Kimi's
	// "used_ratio": 0.4372). It is rendered as the percentage points it denotes,
	// so a declaration cannot silently read a ratio as points and under-report a
	// window by a factor of a hundred. Distinct from "%" rather than inferred from
	// the value, because a reading that sometimes means points and sometimes a
	// ratio cannot be checked and would flicker between the two.
	QuotaFraction
)

// ParsedQuotaPath is a QuotaPath split into the marker it carries and the route
// to walk.
type ParsedQuotaPath struct {
	Kind QuotaPathKind
	// Segments is the dotted route. A segment of all digits indexes a list; a
	// bracket segment selects a list entry by one of its fields; otherwise (or
	// when the container is an object) it is a key.
	Segments []string
	// Selects is parallel to Segments: entry i filters the list segment i reaches
	// when that segment is a bracket selector, and is nil when it is a key.
	Selects []*QuotaSelect
	// Marker is Kind restated, so a caller can tell "this declaration carries no
	// marker" from "this declaration's marker does not describe its value".
	Marker QuotaPathKind
}

// QuotaSelect is a bracket segment: of the list this segment reaches, take the
// first entry whose Field holds Token.
type QuotaSelect struct {
	Field string
	Token string
}

// ErrQuotaPathEmpty is returned for an unset path.
var ErrQuotaPathEmpty = errors.New("path is empty")

// quotaPathArithmetic explains the one thing users reach for that this grammar
// refuses, so a rejected path teaches the right fix.
const quotaPathArithmetic = "division is not supported in a path; use scale for a fixed divisor, or {op, paths} to combine paths"

// ParseQuotaPath parses one quota path expression. It is the single definition of
// the grammar: validation here and evaluation in internal/quota both go through
// it, so the two can never disagree about what a path means.
func ParseQuotaPath(src string) (ParsedQuotaPath, error) {
	if strings.TrimSpace(src) == "" {
		return ParsedQuotaPath{}, ErrQuotaPathEmpty
	}
	if err := checkQuotaPathChars(src); err != nil {
		return ParsedQuotaPath{}, err
	}

	kind, rest := QuotaPlain, src
	if strings.HasPrefix(rest, "$") {
		kind, rest = QuotaCurrency, rest[1:]
	}
	// "%%" is checked before "%": it is the fraction marker, and testing the
	// single "%" first would strip one and leave a stray marker behind.
	if strings.HasSuffix(rest, "%%") {
		if kind == QuotaCurrency {
			return ParsedQuotaPath{}, fmt.Errorf("path %q carries both a currency and a percentage marker", src)
		}
		kind, rest = QuotaFraction, rest[:len(rest)-2]
	} else if strings.HasSuffix(rest, "%") {
		if kind == QuotaCurrency {
			return ParsedQuotaPath{}, fmt.Errorf("path %q carries both a currency and a percentage marker", src)
		}
		kind, rest = QuotaPercent, rest[:len(rest)-1]
	}
	if rest == "" {
		return ParsedQuotaPath{}, fmt.Errorf("path %q has no key after its marker", src)
	}
	// A marker anywhere but its one legal position is a typo, not a path.
	if strings.ContainsAny(rest, "$%") {
		if strings.Contains(rest, "$") && strings.Contains(rest, "%") {
			return ParsedQuotaPath{}, fmt.Errorf("path %q carries both a currency and a percentage marker", src)
		}
		return ParsedQuotaPath{}, fmt.Errorf(
			"path %q may carry only one marker: $ at the start (money), or %% at the end (percentage points) or %%%% (a 0-1 ratio)", src)
	}

	// Split before judging characters: a bracket selector legitimately holds "=",
	// "[" and "]", which are unsupported everywhere else, so the segment parser has
	// to see the boundary to say which case it is looking at.
	raw := strings.Split(rest, ".")
	parsed := ParsedQuotaPath{
		Kind:     kind,
		Marker:   kind,
		Segments: make([]string, len(raw)),
		Selects:  make([]*QuotaSelect, len(raw)),
	}
	for i, seg := range raw {
		key, sel, err := parseQuotaSegment(seg, src)
		if err != nil {
			return ParsedQuotaPath{}, err
		}
		parsed.Segments[i] = key
		parsed.Selects[i] = sel
	}
	return parsed, nil
}

// parseQuotaSegment splits one segment into the key it names and, when it is a
// bracket selector, the field and token it filters by.
//
//	limits          a key, or an index when the container is a list
//	limits[unit=3]  the entry of limits[] whose unit is 3
//
// The token is deliberately unquoted and restricted to the same characters a key
// uses. One form then covers a string field ("general") and a number (3) without
// adding a quoting or escaping rule that a second implementation would have to
// mirror exactly.
func parseQuotaSegment(seg, src string) (string, *QuotaSelect, error) {
	if seg == "" {
		return "", nil, fmt.Errorf("path %q has an empty segment", src)
	}
	open := strings.IndexByte(seg, '[')
	if open < 0 {
		for _, r := range seg {
			if !quotaKeyRune(r) {
				return "", nil, fmt.Errorf("path %q has an unsupported character %q in segment %q", src, r, seg)
			}
		}
		return seg, nil, nil
	}

	key := seg[:open]
	if key == "" {
		return "", nil, fmt.Errorf("path %q has a selector with no key before it", src)
	}
	for _, r := range key {
		if !quotaKeyRune(r) {
			return "", nil, fmt.Errorf("path %q has an unsupported character %q in segment %q", src, r, seg)
		}
	}
	// One selector per segment, closing it.
	if strings.Count(seg, "[") != 1 || !strings.HasSuffix(seg, "]") {
		return "", nil, fmt.Errorf("path %q has a malformed selector in segment %q; write it as key[field=value]", src, seg)
	}
	body := seg[open+1 : len(seg)-1]
	eq := strings.IndexByte(body, '=')
	if eq < 0 {
		return "", nil, fmt.Errorf("path %q has a selector without '=' in segment %q; write it as key[field=value]", src, seg)
	}
	field, token := body[:eq], body[eq+1:]
	if field == "" {
		return "", nil, fmt.Errorf("path %q has a selector naming no field in %q", src, seg)
	}
	if token == "" {
		return "", nil, fmt.Errorf("path %q has a selector with no value in %q", src, seg)
	}
	for _, part := range []struct{ label, text string }{{"field", field}, {"value", token}} {
		for _, r := range part.text {
			if !quotaKeyRune(r) {
				return "", nil, fmt.Errorf("path %q has an unsupported character %q in the selector %s of %q",
					src, r, part.label, seg)
			}
		}
	}
	return key, &QuotaSelect{Field: field, Token: token}, nil
}

// checkQuotaPathChars rejects what cannot be part of any segment, leaving each
// segment's own shape to parseQuotaSegment.
//
// Division and addition are named because the paths users most often reach for
// are a unit conversion ("data.quota / 500000") and a subtraction
// ("total_credits - total_usage"). Both are expressible now — scale for the
// divisor, {op, paths} for the arithmetic — so the message points at the fix
// instead of at an "unsupported character" that hides it. A '*' stays a plain
// unsupported character: it reads as a wildcard far more often than as a
// multiplication.
func checkQuotaPathChars(src string) error {
	body := strings.TrimSuffix(strings.TrimPrefix(src, "$"), "%")
	if strings.ContainsAny(body, "/+") {
		return fmt.Errorf("path %q: %s", src, quotaPathArithmetic)
	}
	for _, r := range src {
		switch {
		case r > 0x7f:
			return fmt.Errorf("path %q has a non-ASCII character", src)
		case r <= ' ' || r == 0x7f:
			return fmt.Errorf("path %q has whitespace", src)
		case r != '-' && r != '=' && r != '[' && r != ']' &&
			strings.ContainsRune("*(){}<>|&?!~^@#\\\"'`,:;", r):
			return fmt.Errorf("path %q has an unsupported character %q", src, r)
		}
	}
	return nil
}

// quotaKeyRune reports whether r may appear in a path segment: letters, digits,
// underscore and hyphen, which is what real API keys are spelled with.
func quotaKeyRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '_', r == '-':
		return true
	}
	return false
}

// Validate reports why this path cannot be used, or nil when it can.
func (p QuotaPath) Validate(field string) error {
	if !p.IsExpr() {
		if _, err := ParseQuotaPath(p.Text); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		return nil
	}
	switch p.Op {
	case QuotaOpSum, QuotaOpMinus:
	default:
		return fmt.Errorf("%s.op %q is not an operation; use %q or %q", field, p.Op, QuotaOpSum, QuotaOpMinus)
	}
	// minus subtracts every later operand from the first, so it needs at least two;
	// sum of one is a no-op worth refusing so the intent is stated plainly. The
	// upper bound keeps a declaration readable and the walk bounded.
	if len(p.Paths) < 2 {
		return fmt.Errorf("%s: %q needs at least two paths, got %d", field, p.Op, len(p.Paths))
	}
	if len(p.Paths) > 8 {
		return fmt.Errorf("%s: %q takes at most 8 paths, got %d", field, p.Op, len(p.Paths))
	}
	for i, operand := range p.Paths {
		parsed, err := ParseQuotaPath(operand)
		if err != nil {
			return fmt.Errorf("%s.paths[%d]: %w", field, i, err)
		}
		// A marker belongs on the combined value, not on a component: a sum of
		// dollars and percentages is not a thing a vendor reports, and accepting the
		// marker here would silently ignore it.
		if parsed.Kind != QuotaPlain {
			return fmt.Errorf("%s.paths[%d]: %q must not carry a $ or %% marker; mark the whole %s instead",
				field, i, operand, p.Op)
		}
	}
	return nil
}

// Kind is the marker this path carries, or QuotaPlain for an unparsable path or an
// expression. A combined value has no single unit a marker could state, so the
// arithmetic form reports QuotaPlain and a currency must be declared beside it.
func (p QuotaPath) Kind() QuotaPathKind {
	if p.IsExpr() {
		return QuotaPlain
	}
	parsed, err := ParseQuotaPath(p.Text)
	if err != nil {
		return QuotaPlain
	}
	return parsed.Kind
}

// IsEmpty reports whether the declaration says nothing at all, which is how the
// API clears one: a `{}` from the UI normalizes to nil.
func (q *QuotaCfg) IsEmpty() bool {
	if q == nil {
		return true
	}
	return q.URL == "" && q.Balance.IsZero() && q.Currency == "" && q.Scale == 0 && len(q.Windows) == 0
}

// IsZero reports whether the path holds nothing, in either shape.
func (p QuotaPath) IsZero() bool {
	return !p.IsExpr() && p.Text == ""
}

// Validate reports why this quota declaration cannot be used, or nil when it can.
// field is the dotted prefix the declaration sits at, so an error names its place
// ("provider.quota.windows[1].used").
func (q *QuotaCfg) Validate(field string) error {
	if q == nil {
		return nil
	}
	if q.IsEmpty() {
		return nil
	}
	if _, err := q.ResolveURL("https://example.invalid"); err != nil {
		return fmt.Errorf("%s.url: %w", field, err)
	}
	if q.Balance.IsZero() && len(q.Windows) == 0 {
		return fmt.Errorf("%s: needs a balance or at least one window", field)
	}
	if !q.Balance.IsZero() {
		if err := q.Balance.Validate(field + ".balance"); err != nil {
			return err
		}
	}
	// Scale is only ever applied to a balance; silently ignoring it on a
	// windows-only declaration would hide a mistake.
	if q.Scale != 0 {
		if math.IsNaN(q.Scale) || math.IsInf(q.Scale, 0) || q.Scale < 0 {
			return fmt.Errorf("%s.scale: must be a finite positive number", field)
		}
		if q.Balance.IsZero() {
			return fmt.Errorf("%s.scale: divides the balance, which this declaration does not set", field)
		}
	}
	if q.Currency != "" {
		if q.Balance.IsZero() {
			return fmt.Errorf("%s.currency: labels a balance, which this declaration does not set", field)
		}
		// An expression has no marker to carry (Kind() reports QuotaPlain), so a
		// currency declared beside arithmetic is the only way to name its unit —
		// and it is exactly what the recipe must state.
		if !q.Balance.IsExpr() && q.Balance.Kind() != QuotaCurrency {
			return fmt.Errorf("%s.currency: needs a balance marked as money (\"$…\")", field)
		}
		if strings.TrimSpace(q.Currency) == "" {
			return fmt.Errorf("%s.currency: must not be blank", field)
		}
	}
	for i := range q.Windows {
		if err := q.Windows[i].Validate(fmt.Sprintf("%s.windows[%d]", field, i)); err != nil {
			return err
		}
	}
	return nil
}

// Validate reports why this window declaration cannot be used, or nil when it can.
func (w *QuotaWindowCfg) Validate(field string) error {
	if strings.TrimSpace(w.Name) == "" {
		return fmt.Errorf("%s.name: a window needs a label", field)
	}
	if w.Used.IsZero() {
		return fmt.Errorf("%s.used: a window needs the value to read", field)
	}
	if err := w.Used.Validate(field + ".used"); err != nil {
		return err
	}
	// Summing a window would floor each component at zero, which is meaningful for
	// a credit pool and meaningless — silently wrong — for a used/limit pair.
	if w.Used.Op == QuotaOpSum {
		return fmt.Errorf("%s.used: %q applies to a balance; use %q on a window", field, QuotaOpSum, QuotaOpMinus)
	}
	if !w.Limit.IsZero() {
		if err := w.Limit.Validate(field + ".limit"); err != nil {
			return err
		}
		// A share of a share is not a thing anyone means.
		if k := w.Limit.Kind(); k == QuotaPercent || k == QuotaFraction {
			return fmt.Errorf("%s.limit: must not be a percentage", field)
		}
	}
	if !w.ResetsAt.IsZero() {
		if err := w.ResetsAt.Validate(field + ".resets_at"); err != nil {
			return err
		}
	}
	// Inverting a bare number has no defined meaning: there is nothing to
	// subtract it from. A percentage inverts against 100, an amount against its
	// limit.
	if k := w.Used.Kind(); w.Invert && k != QuotaPercent && k != QuotaFraction && w.Limit.IsZero() {
		return fmt.Errorf("%s.invert: needs a percentage (%%) or a limit to invert against", field)
	}
	return nil
}

// ResolveURL resolves the declaration's URL against baseOrigin, the origin of the
// downstream's effective base URL. An absolute URL is returned as written; a
// root-relative one is joined to baseOrigin so a region install asks its own host.
func (q *QuotaCfg) ResolveURL(baseOrigin string) (string, error) {
	raw := strings.TrimSpace(q.URL)
	if raw == "" {
		return "", errors.New("a quota declaration needs the endpoint to ask")
	}
	if strings.HasPrefix(raw, "/") {
		if strings.HasPrefix(raw, "//") {
			return "", errors.New("must not be protocol-relative (start with //)")
		}
		origin := strings.TrimSuffix(strings.TrimSpace(baseOrigin), "/")
		if origin == "" {
			return "", errors.New("is a relative path but the downstream has no base URL to resolve it against")
		}
		return origin + raw, nil
	}
	if err := proxy.ValidateOutboundURL(raw); err != nil {
		return "", err
	}
	return raw, nil
}
