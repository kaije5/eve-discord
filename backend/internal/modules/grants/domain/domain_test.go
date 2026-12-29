package domain_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

func TestFeaturesResolveToTheSortedUnionOfTheirScopes(t *testing.T) {
	f, err := domain.NewFeatures([]domain.Feature{
		{Name: "assets", Scopes: []string{"esi-assets.read_assets.v1"}},
		{Name: "wallet", Scopes: []string{"esi-wallet.read_character_wallet.v1", "esi-assets.read_assets.v1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := f.ScopesFor([]string{"wallet", "assets"})
	if !ok || !reflect.DeepEqual(got, []string{"esi-assets.read_assets.v1", "esi-wallet.read_character_wallet.v1"}) {
		t.Fatalf("%v %v", got, ok)
	}
	for _, bad := range [][]string{{"unknown"}, {"assets", "unknown"}, {}} {
		if _, ok := f.ScopesFor(bad); ok {
			t.Fatalf("%v accepted", bad)
		}
	}
}

func TestFeatureRegistryRefusesDuplicatesAndEmptyDefinitions(t *testing.T) {
	for name, list := range map[string][]domain.Feature{
		"duplicate": {{Name: "a", Scopes: []string{"s"}}, {Name: "a", Scopes: []string{"s"}}},
		"no scopes": {{Name: "a"}},
		"no name":   {{Scopes: []string{"s"}}},
	} {
		if _, err := domain.NewFeatures(list); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestGrantCoversScopesOnlyWhenEveryRequestedScopeWasGranted(t *testing.T) {
	if !domain.CoversScopes([]string{"a", "b", "c"}, []string{"a", "c"}) {
		t.Fatal("superset must cover")
	}
	if domain.CoversScopes([]string{"a"}, []string{"a", "b"}) || domain.CoversScopes(nil, []string{"a"}) {
		t.Fatal("missing scope covered")
	}
}

func TestRejectionIsATypedErrorWithASafeMessage(t *testing.T) {
	err := error(domain.Rejected("Nothing was saved."))
	var r *domain.Rejection
	if !errors.As(err, &r) || r.Message != "Nothing was saved." {
		t.Fatal("not a rejection")
	}
	if errors.Is(err, domain.ErrNotFound) {
		t.Fatal("confused with not found")
	}
}

func TestOwnsStateRecognisesOnlyConsentStates(t *testing.T) {
	if !domain.OwnsState("g1.abc") || domain.OwnsState("abc") || domain.OwnsState("") || domain.OwnsState("g2.abc") {
		t.Fatal("state prefix wrong")
	}
}

func TestOffersAreSortedAndCopied(t *testing.T) {
	f, err := domain.NewFeatures([]domain.Feature{{Name: "wallet", Scopes: []string{"b"}}, {Name: "assets", Scopes: []string{"a"}}})
	if err != nil {
		t.Fatal(err)
	}
	o := f.Offers()
	if len(o) != 2 || o[0].Name != "assets" || o[1].Name != "wallet" {
		t.Fatalf("%+v", o)
	}
	o[0].Scopes[0] = "changed"
	if got, _ := f.ScopesFor([]string{"assets"}); got[0] != "a" {
		t.Fatal("offers share memory with the registry")
	}
}
