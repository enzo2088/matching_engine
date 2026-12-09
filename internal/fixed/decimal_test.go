package fixed

import (
	"errors"
	"math"
	"math/big"
	"testing"
)

func TestParseAndString(t *testing.T) {
	tests := []struct {
		in   string
		raw  int64
		want string // canonical String() output
	}{
		{"0", 0, "0"},
		{"-0", 0, "0"},
		{"1", Scale, "1"},
		{"+1", Scale, "1"},
		{"1.5", 150_000_000, "1.5"},
		{"1.50000000", 150_000_000, "1.5"},
		{"0.00000001", 1, "0.00000001"},
		{"-0.00000001", -1, "-0.00000001"},
		{"0.1", 10_000_000, "0.1"},
		{"007.25", 725_000_000, "7.25"},
		{"92233720368.54775807", math.MaxInt64, "92233720368.54775807"},
		{"-92233720368.54775808", math.MinInt64, "-92233720368.54775808"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			d, err := Parse(tt.in)
			if err != nil {
				t.Fatalf("Parse(%q) error: %v", tt.in, err)
			}
			if d.Raw() != tt.raw {
				t.Errorf("Parse(%q).Raw() = %d, want %d", tt.in, d.Raw(), tt.raw)
			}
			if got := d.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		in   string
		want error
	}{
		{"", ErrSyntax},
		{"-", ErrSyntax},
		{".", ErrSyntax},
		{".5", ErrSyntax},
		{"1.", ErrSyntax},
		{"1.2.3", ErrSyntax},
		{"1e8", ErrSyntax},
		{" 1", ErrSyntax},
		{"--1", ErrSyntax},
		{"abc", ErrSyntax},
		{"0.000000001", ErrPrecision},
		{"92233720368.54775808", ErrOverflow},
		{"-92233720368.54775809", ErrOverflow},
		{"99999999999999999999999", ErrOverflow},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			_, err := Parse(tt.in)
			if !errors.Is(err, tt.want) {
				t.Errorf("Parse(%q) error = %v, want %v", tt.in, err, tt.want)
			}
		})
	}
}

func TestAddSub(t *testing.T) {
	max, min := FromRaw(math.MaxInt64), FromRaw(math.MinInt64)
	tick := FromRaw(1)

	tests := []struct {
		name    string
		op      func() (Decimal, error)
		want    string
		wantErr bool
	}{
		{"0.1+0.2 is exact", func() (Decimal, error) { return MustParse("0.1").Add(MustParse("0.2")) }, "0.3", false},
		{"add negative", func() (Decimal, error) { return MustParse("5").Add(MustParse("-7.5")) }, "-2.5", false},
		{"sub", func() (Decimal, error) { return MustParse("1").Sub(MustParse("0.00000001")) }, "0.99999999", false},
		{"max+tick overflows", func() (Decimal, error) { return max.Add(tick) }, "", true},
		{"min-tick overflows", func() (Decimal, error) { return min.Sub(tick) }, "", true},
		{"min+(-tick) overflows", func() (Decimal, error) { return min.Add(FromRaw(-1)) }, "", true},
		{"0-min overflows", func() (Decimal, error) { return Zero.Sub(min) }, "", true},
		{"max+min ok", func() (Decimal, error) { return max.Add(min) }, "-0.00000001", false},
		{"max-max ok", func() (Decimal, error) { return max.Sub(max) }, "0", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.op()
			if tt.wantErr {
				if !errors.Is(err, ErrOverflow) {
					t.Fatalf("error = %v, want ErrOverflow", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.String() != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestMul(t *testing.T) {
	tests := []struct {
		a, b    string
		want    string
		wantErr bool
	}{
		{"2", "3", "6", false},
		{"1.5", "2", "3", false},
		{"0.1", "0.1", "0.01", false},
		{"65000.12", "0.003", "195.00036", false},
		{"-1.5", "2", "-3", false},
		{"-1.5", "-2", "3", false},
		// Truncation toward zero: 0.00000001 * 0.5 = 0.000000005 -> 0
		{"0.00000001", "0.5", "0", false},
		{"-0.00000001", "0.5", "0", false},
		// 1/3-ish: 0.33333333 * 0.33333333 = 0.1111111088888889 -> 0.11111110
		{"0.33333333", "0.33333333", "0.1111111", false},
		{"92233720368.54775807", "1", "92233720368.54775807", false},
		{"-92233720368.54775808", "1", "-92233720368.54775808", false},
		{"92233720368.54775807", "1.00000001", "", true},
		{"-92233720368.54775808", "-1", "", true},
		{"10000000", "10000000", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.a+"*"+tt.b, func(t *testing.T) {
			got, err := MustParse(tt.a).Mul(MustParse(tt.b))
			if tt.wantErr {
				if !errors.Is(err, ErrOverflow) {
					t.Fatalf("error = %v, want ErrOverflow", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.String() != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestFromIntAndNeg(t *testing.T) {
	if d, err := FromInt(42); err != nil || d.String() != "42" {
		t.Errorf("FromInt(42) = %s, %v", d, err)
	}
	if _, err := FromInt(math.MaxInt64/Scale + 1); !errors.Is(err, ErrOverflow) {
		t.Errorf("FromInt overflow: error = %v", err)
	}
	if d, err := MustParse("1.5").Neg(); err != nil || d.String() != "-1.5" {
		t.Errorf("Neg(1.5) = %s, %v", d, err)
	}
	if _, err := FromRaw(math.MinInt64).Neg(); !errors.Is(err, ErrOverflow) {
		t.Errorf("Neg(min): error = %v", err)
	}
}

func TestCompare(t *testing.T) {
	a, b := MustParse("1.00000001"), MustParse("1")
	if a.Cmp(b) != 1 || b.Cmp(a) != -1 || a.Cmp(a) != 0 {
		t.Error("Cmp ordering wrong")
	}
	if !b.LessThan(a) || a.LessThan(b) || !a.Equal(MustParse("1.00000001")) {
		t.Error("LessThan/Equal wrong")
	}
	if Min(a, b) != b || Min(b, a) != b {
		t.Error("Min wrong")
	}
	if !Zero.IsZero() || !a.IsPositive() || !MustParse("-1").IsNegative() {
		t.Error("sign predicates wrong")
	}
}

// FuzzParseRoundTrip checks that String output always parses back to the same value.
func FuzzParseRoundTrip(f *testing.F) {
	for _, s := range []string{"0", "1.5", "-0.00000001", "92233720368.54775807", "-92233720368.54775808"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		d, err := Parse(s)
		if err != nil {
			return
		}
		back, err := Parse(d.String())
		if err != nil {
			t.Fatalf("Parse(%q) ok but re-parse of %q failed: %v", s, d.String(), err)
		}
		if back != d {
			t.Fatalf("round trip: %q -> %s -> %s", s, d, back)
		}
	})
}

// FuzzMul checks Mul against an arbitrary-precision reference.
func FuzzMul(f *testing.F) {
	f.Add(int64(150_000_000), int64(200_000_000))
	f.Add(int64(math.MaxInt64), int64(Scale))
	f.Add(int64(math.MinInt64), int64(-Scale))
	f.Add(int64(-1), int64(50_000_000))
	f.Fuzz(func(t *testing.T, a, b int64) {
		got, err := FromRaw(a).Mul(FromRaw(b))

		// big.Int.Quo truncates toward zero, matching the documented rule.
		want := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
		want.Quo(want, big.NewInt(Scale))
		fits := want.IsInt64()

		if !fits {
			if !errors.Is(err, ErrOverflow) {
				t.Fatalf("%d*%d: want ErrOverflow, got %v (%d)", a, b, err, got.Raw())
			}
			return
		}
		if err != nil {
			t.Fatalf("%d*%d: unexpected error %v", a, b, err)
		}
		if got.Raw() != want.Int64() {
			t.Fatalf("%d*%d: got %d, want %d", a, b, got.Raw(), want.Int64())
		}
	})
}
