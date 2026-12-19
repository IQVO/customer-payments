package shared_test

import (
	"errors"
	"regexp"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/IQVO/customer-payments/internal/domain/shared"
)

// Reference oracles written from the doc comments, not from the code: an id is 1 to MaxID
// characters of A-Z a-z 0-9 . _ : - starting with a letter or a digit; a currency is three
// upper-case ASCII letters.
var (
	spIDOracle       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	spCurrencyOracle = regexp.MustCompile(`^[A-Z]{3}$`)
)

// spText draws strings mostly from the accepted alphabet, its range ends and its neighbours
// (so every boundary of a range check is hit), with a few lengths around the limit.
func spText(t *rapid.T, label string, maxLen int) string {
	valid := rapid.SampledFrom([]rune("aAzZ09mM._:-"))
	near := rapid.SampledFrom([]rune("`{@[/;- \x00é\u00a0"))
	runes := rapid.SliceOfN(rapid.OneOf(valid, valid, valid, near), 0, maxLen).Draw(t, label)
	return string(runes)
}

// TestValidIDPropAgreesWithTheOracle: ValidID accepts exactly what the documented grammar
// accepts, including the 64 / 65 character boundary.
func TestValidIDPropAgreesWithTheOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := spText(t, "id", 8)
		if rapid.IntRange(0, 4).Draw(t, "long") == 0 {
			n := rapid.SampledFrom([]int{shared.MaxID - 1, shared.MaxID, shared.MaxID + 1}).Draw(t, "len")
			for len(s) < n {
				s += "a"
			}
			s = s[:n]
		}
		if got, want := shared.ValidID(s), spIDOracle.MatchString(s); got != want {
			t.Fatalf("ValidID(%q) = %v, the grammar says %v", s, got, want)
		}
	})
}

// TestValidCurrencyPropAgreesWithTheOracle: three upper-case ASCII letters, nothing else.
func TestValidCurrencyPropAgreesWithTheOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		letter := rapid.SampledFrom([]rune("AZMQ"))
		other := rapid.SampledFrom([]rune("@[az0é"))
		c := string(rapid.SliceOfN(rapid.OneOf(letter, letter, letter, other), 0, 4).Draw(t, "currency"))
		if got, want := shared.ValidCurrency(c), spCurrencyOracle.MatchString(c); got != want {
			t.Fatalf("ValidCurrency(%q) = %v, want %v", c, got, want)
		}
	})
}

// TestCheckAmountProp: negative amounts are ErrNegativeAmount, amounts above MaxMinor are
// ErrValidation (and not ErrNegativeAmount), 0..MaxMinor pass.
func TestCheckAmountProp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.OneOf(rapid.SampledFrom([]int64{-1, 0, 1, shared.MaxMinor - 1, shared.MaxMinor, shared.MaxMinor + 1}),
			rapid.Int64()).Draw(t, "n")
		err := shared.CheckAmount(n)
		switch {
		case n < 0:
			if !errors.Is(err, shared.ErrNegativeAmount) || errors.Is(err, shared.ErrValidation) {
				t.Fatalf("CheckAmount(%d) = %v, want ErrNegativeAmount", n, err)
			}
		case n > shared.MaxMinor:
			if !errors.Is(err, shared.ErrValidation) || errors.Is(err, shared.ErrNegativeAmount) {
				t.Fatalf("CheckAmount(%d) = %v, want ErrValidation", n, err)
			}
		case err != nil:
			t.Fatalf("CheckAmount(%d) = %v", n, err)
		}
	})
}

// TestUTCProp: UTC is idempotent, lands in UTC on a whole microsecond, never moves the
// instant by a microsecond or more (and never forward), and keeps the zero time zero.
func TestUTCProp(t *testing.T) {
	zones := []*time.Location{time.UTC, time.FixedZone("BRT", -3*60*60), time.FixedZone("NPT", 5*60*60+45*60)}
	rapid.Check(t, func(t *rapid.T) {
		in := time.Unix(rapid.Int64Range(-1e11, 1e11).Draw(t, "sec"), rapid.Int64Range(0, 999_999_999).Draw(t, "ns")).
			In(rapid.SampledFrom(zones).Draw(t, "zone"))
		got := shared.UTC(in)
		if got.Location() != time.UTC || got.Nanosecond()%1000 != 0 || !shared.UTC(got).Equal(got) || shared.UTC(got) != got {
			t.Fatalf("UTC(%v) = %v", in, got)
		}
		if d := in.Sub(got); d < 0 || d >= time.Microsecond {
			t.Fatalf("UTC(%v) = %v moved the instant by %v", in, got, d)
		}
		if !shared.UTC(time.Time{}).IsZero() || !shared.UTC(time.Time{}.In(zones[1])).IsZero() {
			t.Fatal("UTC of the zero time is not zero")
		}
	})
}
