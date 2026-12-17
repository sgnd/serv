package rv

import (
	"math"
	"math/big"
	"math/rand/v2"
	"testing"
)

// A whole number becomes a float as big numbers say it must, in every
// rounding mode and width.
func TestFromIntInEveryMode(t *testing.T) {
	modes := []big.RoundingMode{big.ToNearestEven, big.ToZero, big.ToNegativeInf, big.ToPositiveInf, big.ToNearestAway}
	values := []uint64{0, 1, 1<<24 + 1, 1<<25 + 2, 1<<53 + 1, 1<<54 + 2, 3<<53 + 3, 1 << 63, math.MaxUint64, math.MaxUint64 - 1023}
	r := rand.New(rand.NewPCG(1, 2))
	for range 5000 {
		values = append(values, r.Uint64()>>r.IntN(64))
	}
	for _, v := range values {
		for rm, mode := range modes {
			for _, digits := range []int{24, 53} {
				for _, negative := range []bool{false, true} {
					x := new(big.Float).SetPrec(64).SetUint64(v)
					if negative && v != 0 {
						x.Neg(x)
					}
					want, _ := new(big.Float).SetMode(mode).SetPrec(uint(digits)).Set(x).Float64()
					if got := fromInt(negative && v != 0, v, digits, uint32(rm)); got != want {
						t.Fatalf("%d (negative %v) to %d digits in mode %d: %v, want %v", v, negative, digits, rm, got, want)
					}
				}
			}
		}
	}
}
