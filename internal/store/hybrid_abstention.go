package store

import (
	"math"
	"slices"
)

const (
	minVectorCalibDocs     = 20
	vectorMADScale         = 1.4826
	vectorExtremeTailAlpha = 0.05
	vectorMinK             = 3.0
	vectorMaxK             = 4.6
	vectorCorrobK          = 2.0
	vectorBaseMinMargin    = 0.06
	vectorHardCosFloor     = 0.20
)

type vectorDistStats struct {
	calibrated      bool
	n               int
	median          float32
	sigmaRob        float32
	kFactor         float64
	threshold       float32
	corrobThreshold float32
}

// normalUpperTailZ returns z clamped to [vectorMinK, vectorMaxK] such that
// P(Z >= z) <= alpha / n under a standard normal tail approximation.
func normalUpperTailZ(n int, alpha float64) float64 {
	if n <= 0 || alpha <= 0 {
		return vectorMaxK
	}
	if alpha >= 1 {
		return vectorMinK
	}
	target := alpha / float64(n)
	lo, hi := 0.0, 8.0
	for range 40 {
		mid := 0.5 * (lo + hi)
		if 0.5*math.Erfc(mid/math.Sqrt2) > target {
			lo = mid
		} else {
			hi = mid
		}
	}
	return min(max(hi, vectorMinK), vectorMaxK)
}

func medianFloat32(sorted []float32) float32 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	mid := n / 2
	if n%2 == 1 {
		return sorted[mid]
	}
	return 0.5 * (sorted[mid-1] + sorted[mid])
}

func computeAdaptiveVectorThreshold(cosines []float32, fallbackMinCos float32) vectorDistStats {
	if len(cosines) < minVectorCalibDocs {
		return vectorDistStats{
			calibrated:      false,
			n:               len(cosines),
			threshold:       fallbackMinCos,
			corrobThreshold: fallbackMinCos,
		}
	}

	sorted := make([]float32, len(cosines))
	copy(sorted, cosines)
	slices.Sort(sorted)
	med := medianFloat32(sorted)

	devs := make([]float32, len(sorted))
	for i, v := range sorted {
		devs[i] = float32(math.Abs(float64(v - med)))
	}
	slices.Sort(devs)
	mad := medianFloat32(devs)
	sigmaRob := float32(vectorMADScale * float64(mad))
	q16Idx := int(float64(len(sorted)-1) * 0.158655)
	if sigmaLeft := med - sorted[q16Idx]; sigmaLeft > sigmaRob {
		sigmaRob = sigmaLeft
	}

	k := normalUpperTailZ(len(cosines), vectorExtremeTailAlpha)
	headroom := max(0.0, 1.0-float64(med))
	minMargin := min(vectorBaseMinMargin, 0.25*headroom)

	thresh := float64(med) + max(k*float64(sigmaRob), minMargin)
	if thresh < vectorHardCosFloor {
		thresh = vectorHardCosFloor
	}

	corrob := float64(med) + max(vectorCorrobK*float64(sigmaRob), minMargin*0.5)
	if corrob < vectorHardCosFloor*0.75 {
		corrob = vectorHardCosFloor * 0.75
	}

	return vectorDistStats{
		calibrated:      true,
		n:               len(cosines),
		median:          med,
		sigmaRob:        sigmaRob,
		kFactor:         k,
		threshold:       float32(thresh),
		corrobThreshold: float32(corrob),
	}
}

func filterTopHitsByThreshold(top []scoredVecHit, threshold float32) []scoredVecHit {
	out := top[:0]
	for _, hit := range top {
		if hit.cos >= threshold {
			out = append(out, hit)
		}
	}
	return out
}
