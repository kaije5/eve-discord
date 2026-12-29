package application_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

const day = 86_400_000

var now = clock.Millis(1000 * day)

// neverStore fails the test when anything reaches storage: invalid requests are refused first.
type neverStore struct {
	application.Store
	t *testing.T
}

func (s neverStore) AddLot(context.Context, application.NewLot) (string, error) {
	s.t.Helper()
	s.t.Error("an invalid purchase reached storage")
	return "", nil
}
func (s neverStore) AddSale(context.Context, application.NewSale) (string, error) {
	s.t.Helper()
	s.t.Error("an invalid sale reached storage")
	return "", nil
}
func (s neverStore) AddTransfer(context.Context, application.NewTransfer) (string, error) {
	s.t.Helper()
	s.t.Error("an invalid transfer reached storage")
	return "", nil
}

func service(t *testing.T) (*application.Service, actor.Actor) {
	return application.NewService(neverStore{t: t}, clock.NewManual(now), false), actors.For(t, strings.Repeat("a", 32))
}

func ptr[T any](v T) *T { return &v }

func lot(mod func(*application.LotRequest)) application.LotRequest {
	r := application.LotRequest{TypeID: 34, Quantity: 1, UnitCost: ptr("5"), Fees: "0", AcquiredAt: ptr(now - 5*day), Category: "unclassified"}
	mod(&r)
	return r
}

func TestBadPurchasesAreRefusedWithAFixedMessageBeforeStorage(t *testing.T) {
	svc, a := service(t)
	for name, req := range map[string]application.LotRequest{
		"zero quantity":        lot(func(r *application.LotRequest) { r.Quantity = 0 }),
		"negative cost":        lot(func(r *application.LotRequest) { r.UnitCost = ptr("-5") }),
		"exponent":             lot(func(r *application.LotRequest) { r.UnitCost = ptr("1e3") }),
		"three decimals":       lot(func(r *application.LotRequest) { r.UnitCost = ptr("1.001") }),
		"fees not an amount":   lot(func(r *application.LotRequest) { r.Fees = "lots" }),
		"quantity too large":   lot(func(r *application.LotRequest) { r.Quantity = 2_000_000_000_000 }),
		"unknown activity":     lot(func(r *application.LotRequest) { r.Category = "piracy" }),
		"future date":          lot(func(r *application.LotRequest) { r.AcquiredAt = ptr(now + 30*day) }),
		"negative date":        lot(func(r *application.LotRequest) { r.AcquiredAt = ptr(clock.Millis(-1)) }),
		"long note":            lot(func(r *application.LotRequest) { r.Note = strings.Repeat("x", 81) }),
		"total over 64 bits":   lot(func(r *application.LotRequest) { r.Quantity = 1_000_000_000_000; r.UnitCost = ptr("90000000000000") }),
		"character out of int": lot(func(r *application.LotRequest) { r.CharacterID = ptr(uint64(1) << 63) }),
	} {
		_, err := svc.AddLot(context.Background(), a, req)
		var inv *application.InvalidError
		if !errors.As(err, &inv) || inv.Message == "" {
			t.Errorf("%s: got %v, want a fixed invalid message", name, err)
		}
	}
}

func TestBadSalesAndTransfersAreRefusedBeforeStorage(t *testing.T) {
	svc, a := service(t)
	huge := application.SaleRequest{TypeID: 34, Quantity: 1_000_000_000_000, UnitPrice: "90000000000000", Category: "unclassified"}
	if _, err := svc.AddSale(context.Background(), a, huge); !isInvalid(err) {
		t.Errorf("a total beyond 64 bits: %v", err)
	}
	for name, req := range map[string]application.TransferRequest{
		"to itself":             {Kind: "isk", FromCharacter: 1, ToCharacter: 1, Amount: ptr("5")},
		"unknown kind":          {Kind: "gift", FromCharacter: 1, ToCharacter: 2},
		"isk without amount":    {Kind: "isk", FromCharacter: 1, ToCharacter: 2},
		"isk with an item":      {Kind: "isk", FromCharacter: 1, ToCharacter: 2, Amount: ptr("5"), TypeID: ptr(uint32(34))},
		"goods without type":    {Kind: "goods", FromCharacter: 1, ToCharacter: 2, Quantity: ptr(uint64(3))},
		"goods without count":   {Kind: "goods", FromCharacter: 1, ToCharacter: 2, TypeID: ptr(uint32(34))},
		"goods with an amount":  {Kind: "goods", FromCharacter: 1, ToCharacter: 2, TypeID: ptr(uint32(34)), Quantity: ptr(uint64(3)), Amount: ptr("5")},
		"negative isk transfer": {Kind: "isk", FromCharacter: 1, ToCharacter: 2, Amount: ptr("-5")},
	} {
		if _, err := svc.AddTransfer(context.Background(), a, req); !isInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := svc.Classify(context.Background(), a, application.TransferRecord, strings.Repeat("a", 32), "gas", 1); !isInvalid(err) {
		t.Errorf("a transfer has no activity: %v", err)
	}
}

func isInvalid(err error) bool {
	var inv *application.InvalidError
	return errors.As(err, &inv)
}
