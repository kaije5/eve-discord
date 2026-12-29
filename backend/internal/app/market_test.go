package app

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	accapp "github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	accdomain "github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	alertsapp "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
)

func TestPermissionsOfAccountsMapOneToOneAndAnUnknownValueNeverAllowsASend(t *testing.T) {
	for in, want := range map[accapp.NotificationPermission]alertsapp.Permission{
		accapp.NoConsent: alertsapp.NoConsent,
		accapp.Allowed:   alertsapp.Allowed,
		accapp.Blocked:   alertsapp.Blocked,
	} {
		if got, err := permissionOf(in); err != nil || got != want {
			t.Errorf("permissionOf(%v) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := permissionOf(accapp.NotificationPermission(99)); err == nil || fault.CategoryOf(err) != fault.PermanentInfra {
		t.Fatalf("an unknown permission must be an error, got %v", err)
	}
}

func TestBlockReasonsRecordTheDiscordCodeThatCausedThem(t *testing.T) {
	for in, want := range map[alertsapp.BlockReason]accdomain.DeliveryCode{
		alertsapp.BlockedByUser:   accdomain.CodeBlocked,
		alertsapp.AppUninstalled:  accdomain.CodeAppUninstalled,
		alertsapp.BlockedOther:    accdomain.CodeOther,
		alertsapp.BlockReason(77): accdomain.CodeOther,
	} {
		if got := blockCode(in); got != want {
			t.Errorf("blockCode(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestTheMarketLinkRefusesUntilItIsWiredInsteadOfReportingZeroAlerts(t *testing.T) {
	var l marketLink
	ws, _ := id.ParseWorkspace(id.Random{}.Hex())
	if n, err := l.ActiveAlerts(context.Background(), ws); err == nil || n != 0 || fault.CategoryOf(err) != fault.PermanentInfra {
		t.Fatalf("an unwired link answered %d, %v; an unknown count must be an error, never zero", n, err)
	}
	if _, err := l.EraseUser(context.Background(), id.NewDiscordUser(1)); err == nil {
		t.Fatal("an unwired link erased nothing and reported success")
	}
	if l.Module() != "market-alerts" {
		t.Fatalf("module = %q", l.Module())
	}
}
