package domain_test

import (
	"math/rand"
	"reflect"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

func order(loc uint64, buy bool, price int64, remain, minVol uint32) domain.Order {
	p, err := money.NewPrice(price)
	if err != nil {
		panic(err)
	}
	return domain.Order{LocationID: loc, IsBuy: buy, Price: p, VolumeRemain: remain, MinVolume: minVol}
}

// The answer depends on the orders, never on the order they arrive in.
func TestAggregateDoesNotDependOnTheOrderOfTheOrders(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for range 200 {
		n := rng.Intn(40)
		orders := make([]domain.Order, n)
		for i := range orders {
			orders[i] = order(uint64(60003760+rng.Intn(4)), rng.Intn(2) == 0, int64(1+rng.Intn(1000)), uint32(rng.Intn(50)), uint32(rng.Intn(3)))
		}
		shuffled := append([]domain.Order(nil), orders...)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if a, b := domain.Aggregate(orders), domain.Aggregate(shuffled); !reflect.DeepEqual(a, b) {
			t.Fatalf("orders %v\nin order: %v\nshuffled: %v", orders, a, b)
		}
	}
}

// Each side of a location adds up the units of its eligible orders only.
func TestVolumesSumPerSideOverEligibleOrdersOnly(t *testing.T) {
	const jita = 60003760
	rows := domain.Aggregate([]domain.Order{
		order(jita, false, 500, 10, 1), order(jita, false, 400, 5, 1), order(jita, false, 100, 0, 1), // sold out: ignored
		order(jita, true, 300, 7, 1), order(jita, true, 350, 2, 1), order(jita, true, 900, 99, 5), // needs five units: ignored
	})
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	r := rows[0]
	if r.SellVolume != 15 || r.BuyVolume != 9 || r.BestSell.Hundredths() != 400 || r.BestBuy.Hundredths() != 350 {
		t.Fatalf("row = %+v", r)
	}
}
