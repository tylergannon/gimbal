package observation

import "testing"

// Pricing tests run serially with a catalog owned by the test.
func useTestModelPrices(t *testing.T) modelPrice {
	t.Helper()
	original := modelPrices
	t.Cleanup(func() { modelPrices = original })
	price := modelPrice{id: "fixture-model", input: 2, output: 8, cacheRead: 1, cacheWrite: 3}
	modelPrices = []modelPrice{price, {id: "fixture-model-high", output: 9}}
	return price
}

func TestModelPriceFor(t *testing.T) {
	base := useTestModelPrices(t)
	for _, tc := range []struct {
		id   string
		want modelPrice
	}{
		{base.id, base},
		{base.id + "-low", base},
		{base.id + "-high", modelPrice{id: base.id + "-high", output: 9}},
	} {
		if got, ok := modelPriceFor(tc.id); !ok || got != tc.want {
			t.Errorf("price for %s = %#v, %t; want %#v", tc.id, got, ok, tc.want)
		}
	}
	if _, ok := modelPriceFor("not-a-priced-model"); ok {
		t.Fatal("unknown model has a price")
	}
}

func TestPricedCost(t *testing.T) {
	price := useTestModelPrices(t)
	cost, ok := pricedCost(price.id, Tokens{
		Input: 1_000_000, CacheRead: 2_000_000, CacheWrite: 3_000_000,
		Output: 4_000_000, Reasoning: 5_000_000,
	})
	if !ok || cost != 85 {
		t.Fatalf("priced cost = %v, %t; want 85, true", cost, ok)
	}
	if cost, ok := pricedCost("not-a-priced-model", Tokens{}); ok || cost != 0 {
		t.Fatalf("unknown price = %v, %t; want 0, false", cost, ok)
	}
}

func TestTotalCostUsesCatalogAndStatedFallback(t *testing.T) {
	price := useTestModelPrices(t)
	total := Total{ByModel: map[string]Usage{
		price.id:        {Tokens: Tokens{Input: 1_000_000, Output: 125_000}, StatedCost: 42},
		"private-model": {StatedCost: 0.5},
	}}
	cost, ok := TotalCost(total)
	if !ok || cost != 3.5 {
		t.Fatalf("total cost = %v, %t; want 3.5, true", cost, ok)
	}

	total.ByModel["unpriced-model"] = Usage{Input: 1}
	if cost, ok := TotalCost(total); ok || cost != 0 {
		t.Fatalf("incomplete total = %v, %t; want 0, false", cost, ok)
	}
}
