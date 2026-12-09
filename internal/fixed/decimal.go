// Package fixed implements the fixed-point decimal type used for every price,
// quantity, and notional value in the engine.
//
// A Decimal is an int64 count of 10^-8 units, so 1.5 is stored as 150_000_000.
// The representable range is about ±92,233,720,368.54775807.
//
// Rules:
//   - Arithmetic never wraps silently. Operations that can overflow return ErrOverflow.
//   - Mul truncates toward zero. This is the only rounding rule in the package.
//   - Parse rejects input with more than 8 fractional digits instead of rounding it.
package fixed

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

// Decimals is the number of fractional digits.
const Decimals = 8

// Scale is 10^Decimals: the raw value of 1.
const Scale = 100_000_000

var (
	ErrOverflow  = errors.New("fixed: overflow")
	ErrSyntax    = errors.New("fixed: invalid syntax")
	ErrPrecision = errors.New("fixed: more than 8 fractional digits")
)

// Decimal is a fixed-point number with 8 fractional digits.
// The zero value is 0.
type Decimal struct {
	raw int64
}

var (
	Zero = Decimal{}
	One  = Decimal{raw: Scale}
)

// FromRaw builds a Decimal from its raw 10^-8 unit count.
func FromRaw(raw int64) Decimal { return Decimal{raw: raw} }

// Raw returns the raw 10^-8 unit count.
func (d Decimal) Raw() int64 { return d.raw }

// FromInt converts a whole number, returning ErrOverflow if n*Scale does not fit.
func FromInt(n int64) (Decimal, error) {
	if n > math.MaxInt64/Scale || n < math.MinInt64/Scale {
		return Zero, fmt.Errorf("%w: FromInt(%d)", ErrOverflow, n)
	}
	return Decimal{raw: n * Scale}, nil
}

// Parse reads a decimal string such as "1.5", "-0.00000001", or "42".
// It accepts an optional leading '-' or '+', and requires at least one digit
// before the point and at least one digit after it if a point is present.
func Parse(s string) (Decimal, error) {
	orig := s
	if s == "" {
		return Zero, fmt.Errorf("%w: %q", ErrSyntax, orig)
	}
	neg := false
	switch s[0] {
	case '-':
		neg = true
		s = s[1:]
	case '+':
		s = s[1:]
	}

	intPart, fracPart, hasPoint := strings.Cut(s, ".")
	if intPart == "" || (hasPoint && fracPart == "") || !allDigits(intPart) || !allDigits(fracPart) {
		return Zero, fmt.Errorf("%w: %q", ErrSyntax, orig)
	}
	if len(fracPart) > Decimals {
		return Zero, fmt.Errorf("%w: %q", ErrPrecision, orig)
	}

	// Build the magnitude as uint64 so that MinInt64 (magnitude 2^63) can be parsed.
	ip, err := strconv.ParseUint(intPart, 10, 64)
	if err != nil {
		return Zero, fmt.Errorf("%w: %q", ErrOverflow, orig)
	}
	var fp uint64
	if fracPart != "" {
		fp, _ = strconv.ParseUint(fracPart+strings.Repeat("0", Decimals-len(fracPart)), 10, 64)
	}
	hi, lo := bits.Mul64(ip, Scale)
	mag, carry := bits.Add64(lo, fp, 0)
	if hi != 0 || carry != 0 {
		return Zero, fmt.Errorf("%w: %q", ErrOverflow, orig)
	}
	d, ok := fromMagnitude(mag, neg)
	if !ok {
		return Zero, fmt.Errorf("%w: %q", ErrOverflow, orig)
	}
	return d, nil
}

// MustParse is Parse that panics on error. Use it only for constants and tests.
func MustParse(s string) Decimal {
	d, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return d
}

// String returns the shortest exact representation, e.g. "1.5", "0", "-0.00000001".
func (d Decimal) String() string {
	neg, mag := d.magnitude()
	ip, fp := mag/Scale, mag%Scale

	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(strconv.FormatUint(ip, 10))
	if fp != 0 {
		frac := strconv.FormatUint(fp, 10)
		b.WriteByte('.')
		b.WriteString(strings.Repeat("0", Decimals-len(frac)))
		b.WriteString(strings.TrimRight(frac, "0"))
	}
	return b.String()
}

// Add returns d+e, or ErrOverflow.
func (d Decimal) Add(e Decimal) (Decimal, error) {
	r := d.raw + e.raw
	// Overflow iff both operands have the same sign and the result's sign differs.
	if (d.raw >= 0) == (e.raw >= 0) && (r >= 0) != (d.raw >= 0) {
		return Zero, fmt.Errorf("%w: %s + %s", ErrOverflow, d, e)
	}
	return Decimal{raw: r}, nil
}

// Sub returns d-e, or ErrOverflow.
func (d Decimal) Sub(e Decimal) (Decimal, error) {
	r := d.raw - e.raw
	// Overflow iff the operands have different signs and the result's sign differs from d.
	if (d.raw >= 0) != (e.raw >= 0) && (r >= 0) != (d.raw >= 0) {
		return Zero, fmt.Errorf("%w: %s - %s", ErrOverflow, d, e)
	}
	return Decimal{raw: r}, nil
}

// Mul returns d*e truncated toward zero, or ErrOverflow.
// The intermediate product is computed in 128 bits, so no precision is lost before truncation.
func (d Decimal) Mul(e Decimal) (Decimal, error) {
	dn, dm := d.magnitude()
	en, em := e.magnitude()
	hi, lo := bits.Mul64(dm, em)
	if hi >= Scale { // the quotient would not fit in 64 bits
		return Zero, fmt.Errorf("%w: %s * %s", ErrOverflow, d, e)
	}
	q, _ := bits.Div64(hi, lo, Scale) // remainder discarded: truncation toward zero
	r, ok := fromMagnitude(q, dn != en)
	if !ok {
		return Zero, fmt.Errorf("%w: %s * %s", ErrOverflow, d, e)
	}
	return r, nil
}

// Neg returns -d, or ErrOverflow for the minimum value.
func (d Decimal) Neg() (Decimal, error) {
	if d.raw == math.MinInt64 {
		return Zero, fmt.Errorf("%w: -(%s)", ErrOverflow, d)
	}
	return Decimal{raw: -d.raw}, nil
}

// Cmp returns -1, 0, or +1.
func (d Decimal) Cmp(e Decimal) int {
	switch {
	case d.raw < e.raw:
		return -1
	case d.raw > e.raw:
		return 1
	}
	return 0
}

func (d Decimal) Equal(e Decimal) bool    { return d.raw == e.raw }
func (d Decimal) LessThan(e Decimal) bool { return d.raw < e.raw }
func (d Decimal) IsZero() bool            { return d.raw == 0 }
func (d Decimal) IsPositive() bool        { return d.raw > 0 }
func (d Decimal) IsNegative() bool        { return d.raw < 0 }

// Min returns the smaller of d and e.
func Min(d, e Decimal) Decimal {
	if e.raw < d.raw {
		return e
	}
	return d
}

// magnitude returns the sign and absolute value. It is valid for MinInt64 (2^63).
func (d Decimal) magnitude() (neg bool, mag uint64) {
	if d.raw < 0 {
		return true, -uint64(d.raw) // two's-complement negation in unsigned space
	}
	return false, uint64(d.raw)
}

// fromMagnitude is the inverse of magnitude. ok is false if the value does not fit in int64.
func fromMagnitude(mag uint64, neg bool) (Decimal, bool) {
	if neg {
		if mag > 1<<63 {
			return Zero, false
		}
		return Decimal{raw: int64(-mag)}, true
	}
	if mag > math.MaxInt64 {
		return Zero, false
	}
	return Decimal{raw: int64(mag)}, true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
