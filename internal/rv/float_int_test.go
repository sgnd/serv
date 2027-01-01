package rv

import (
	"math"
	"math/big"
	"math/rand/v2"
	"testing"
)

// A whole number becomes a float as big numbers say it must, in every
// rounding mode and width, and the flag says when it is not the same number.
func TestFromIntInEveryMode(t *testing.T) {
	modes := []big.RoundingMode{big.ToNearestEven, big.ToZero, big.ToNegativeInf, big.ToPositiveInf, big.ToNearestAway}
	values := []uint64{0, 1, 1<<24 + 1, 1<<25 + 2, 1<<53 + 1, 1<<54 + 2, 3<<53 + 3, 1 << 63, math.MaxUint64, math.MaxUint64 - 1023}
	r := rand.New(rand.NewPCG(1, 2))
	for range 5000 {
		values = append(values, r.Uint64()>>r.IntN(64))
	}
	for _, v := range values {
		for rm, mode := range modes {
			for _, f := range []*format{&single, &double} {
				for _, negative := range []bool{false, true} {
					x := new(big.Float).SetPrec(64).SetUint64(v)
					if negative && v != 0 {
						x.Neg(x)
					}
					rounded := new(big.Float).SetMode(mode).SetPrec(f.digits).Set(x)
					want, _ := rounded.Float64()
					number, flags := f.fromInt(negative && v != 0, v, uint32(rm))
					got := math.Float64frombits(number)
					if f == &single {
						got = float64(math.Float32frombits(uint32(number)))
					}
					if got != want || flags != flagNX*b2u(rounded.Cmp(x) != 0) {
						t.Fatalf("%d (negative %v) to %d digits in mode %d: %v with flags %#x, want %v", v, negative, f.digits, rm, got, flags, want)
					}
				}
			}
		}
	}
}
