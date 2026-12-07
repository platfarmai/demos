package main

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Exact integer money & tiered pricing rules for svc-catalog.
//
// Unit prices are stored as integer micros (1 major currency unit = 1,000,000 micros),
// allowing fractional unit prices such as $0.285 or $0.00125 per unit without losing
// precision. Every payable total is computed as an integer number of minor units (cents)
// using half-up integer division — zero floating point arithmetic.
//
//	subtotalCents = round(unitPriceMicros * amount / 10,000)
//	discountCents = round(subtotalCents * discountBps / 10,000)
//	totalCents    = subtotalCents - discountCents
//
// The discount tier with the highest minAmount <= amount applies to the entire order.
const (
	microsPerCent      = 10_000
	microsPerUnit      = 1_000_000
	bpsDenominator     = 10_000
	maxUnitPriceMicros = 10_000_000_000 // 10,000.000000 per unit
	maxAmountLimit     = 1_000_000
	maxDiscountBps     = 9_000
	minPriceAdjustBps  = -9_000
	maxPriceAdjustBps  = 100_000
)

var (
	errPriceInput    = errors.New("price inputs out of range")
	errPriceTooSmall = errors.New("order total rounds to less than one minor unit")
	decimalPriceRe   = regexp.MustCompile(`^[0-9]{1,5}(\.[0-9]{1,6})?$`)
)

type Tier struct {
	MinAmount   int64 `json:"minAmount"`
	DiscountBps int   `json:"discountBps"`
}

type Price struct {
	UnitPriceMicros int64 `json:"unitPriceMicros"`
	Amount          int64 `json:"amount"`
	SubtotalCents   int64 `json:"subtotalCents"`
	DiscountBps     int   `json:"discountBps"`
	DiscountCents   int64 `json:"discountCents"`
	TotalCents      int64 `json:"totalCents"`
	TierMinAmount   int64 `json:"tierMinAmount"` // 0 when no tier applies
}

// roundDiv divides non-negative n by positive d, rounding half up.
func roundDiv(n, d int64) int64 { return (n + d/2) / d }

// pickTier returns the highest-threshold tier that applies to amount.
func pickTier(tiers []Tier, amount int64) (Tier, bool) {
	var best Tier
	found := false
	for _, t := range tiers {
		if t.MinAmount <= amount && (!found || t.MinAmount > best.MinAmount) {
			best, found = t, true
		}
	}
	return best, found
}

// nextTier returns the closest tier strictly above amount, for "buy N more to save" hints.
func nextTier(tiers []Tier, amount int64) (Tier, bool) {
	var best Tier
	found := false
	for _, t := range tiers {
		if t.MinAmount > amount && (!found || t.MinAmount < best.MinAmount) {
			best, found = t, true
		}
	}
	return best, found
}

func computePrice(unitPriceMicros, amount int64, tiers []Tier) (Price, error) {
	if unitPriceMicros < 1 || unitPriceMicros > maxUnitPriceMicros || amount < 1 || amount > maxAmountLimit {
		return Price{}, errPriceInput
	}
	p := Price{UnitPriceMicros: unitPriceMicros, Amount: amount}
	// Max product is 1e10 * 1e6 = 1e16, safely inside int64 (~9.22e18).
	p.SubtotalCents = roundDiv(unitPriceMicros*amount, microsPerCent)
	if t, ok := pickTier(tiers, amount); ok {
		if t.DiscountBps < 0 || t.DiscountBps > maxDiscountBps {
			return Price{}, errPriceInput
		}
		p.DiscountBps = t.DiscountBps
		p.TierMinAmount = t.MinAmount
		p.DiscountCents = roundDiv(p.SubtotalCents*int64(t.DiscountBps), bpsDenominator)
	}
	p.TotalCents = p.SubtotalCents - p.DiscountCents
	if p.TotalCents < 1 {
		return Price{}, errPriceTooSmall
	}
	return p, nil
}

// validateTiers validates a bulk discount ladder and returns it sorted by minAmount.
// Discounts must be monotonic non-decreasing as minAmount grows.
func validateTiers(tiers []Tier, maxAmount int64) ([]Tier, error) {
	out := append([]Tier(nil), tiers...)
	sort.Slice(out, func(i, j int) bool { return out[i].MinAmount < out[j].MinAmount })
	for i, t := range out {
		if t.MinAmount < 1 {
			return nil, errors.New("tier minAmount must be at least 1")
		}
		if maxAmount > 0 && t.MinAmount > maxAmount {
			return nil, fmt.Errorf("tier minAmount %d exceeds product maxAmount %d", t.MinAmount, maxAmount)
		}
		if t.DiscountBps < 1 || t.DiscountBps > maxDiscountBps {
			return nil, fmt.Errorf("tier discountBps must be between 1 and %d", maxDiscountBps)
		}
		if i > 0 {
			if t.MinAmount == out[i-1].MinAmount {
				return nil, fmt.Errorf("duplicate tier minAmount %d", t.MinAmount)
			}
			if t.DiscountBps < out[i-1].DiscountBps {
				return nil, errors.New("a higher tier cannot have a smaller discount than a lower one")
			}
		}
	}
	return out, nil
}

func validateAmount(minAmount, maxAmount, step, amount int64) error {
	if amount < minAmount || amount > maxAmount {
		return fmt.Errorf("amount must be between %d and %d", minAmount, maxAmount)
	}
	if step > 1 && amount%step != 0 {
		return fmt.Errorf("amount must be a multiple of %d", step)
	}
	return nil
}

// sellableMax returns the largest orderable quantity given product limits and available stock,
// aligned to step. Returns 0 when stock cannot satisfy minAmount.
func sellableMax(minAmount, maxAmount, step, available int64) int64 {
	m := min(maxAmount, available)
	if step > 1 {
		m -= m % step
	}
	if m < minAmount {
		return 0
	}
	return m
}

// parseDecimalMicros converts a decimal string such as "0.29" or "12.345678" to integer micros.
func parseDecimalMicros(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if !decimalPriceRe.MatchString(s) {
		return 0, errors.New("unit price must be a decimal such as 0.29, with up to 6 decimal places")
	}
	whole, frac, _ := strings.Cut(s, ".")
	frac += strings.Repeat("0", 6-len(frac))
	w, _ := strconv.ParseInt(whole, 10, 64)
	f, _ := strconv.ParseInt(frac, 10, 64)
	micros := w*microsPerUnit + f
	if micros < 1 || micros > maxUnitPriceMicros {
		return 0, fmt.Errorf("unit price must be above 0 and at most %d", maxUnitPriceMicros/microsPerUnit)
	}
	return micros, nil
}

// formatMicros renders integer micros as a decimal with at least two fractional digits:
// 290000 -> "0.29", 285000 -> "0.285", 12000000 -> "12.00".
func formatMicros(micros int64) string {
	if micros < 0 {
		return "-" + formatMicros(-micros)
	}
	frac := fmt.Sprintf("%06d", micros%microsPerUnit)
	frac = frac[:2] + strings.TrimRight(frac[2:], "0")
	return strconv.FormatInt(micros/microsPerUnit, 10) + "." + frac
}

func validateAdjustBps(bps int) error {
	if bps < minPriceAdjustBps || bps > maxPriceAdjustBps {
		return fmt.Errorf("priceAdjustBps must be between %d and %d", minPriceAdjustBps, maxPriceAdjustBps)
	}
	return nil
}

// resolveAdjustBps picks the highest-priority markup/discount bps:
// variant override > product override > sync rule > global config default > 0.
func resolveAdjustBps(variantBps, productBps, ruleBps *int, defaultBps int) int {
	if variantBps != nil {
		return *variantBps
	}
	if productBps != nil {
		return *productBps
	}
	if ruleBps != nil {
		return *ruleBps
	}
	return defaultBps
}

// applyAdjustBps applies a markup (+bps) or discount (-bps) to a base unit price
// in micros using half-up integer arithmetic, clamped to 1..maxUnitPriceMicros.
func applyAdjustBps(sourceMicros int64, bps int) int64 {
	if sourceMicros < 1 {
		return 1
	}
	if sourceMicros > maxUnitPriceMicros {
		sourceMicros = maxUnitPriceMicros
	}
	factor := int64(bpsDenominator + bps)
	if factor < 1 {
		factor = 1
	}
	adjusted := roundDiv(sourceMicros*factor, bpsDenominator)
	if adjusted < 1 {
		return 1
	}
	if adjusted > maxUnitPriceMicros {
		return maxUnitPriceMicros
	}
	return adjusted
}
