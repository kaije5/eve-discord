package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/jobs"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

type fakeSvc struct {
	grant     domain.Grant
	lookupErr error
	syncErr   error
	synced    []syncCall
}

type syncCall struct {
	ws     id.Workspace
	gid    id.Grant
	source string
	gen    int64
}

func (f *fakeSvc) Lookup(context.Context, id.Grant) (domain.Grant, error) {
	return f.grant, f.lookupErr
}
func (f *fakeSvc) SyncGrant(_ context.Context, a actor.Actor, g id.Grant, source string, gen int64) error {
	f.synced = append(f.synced, syncCall{a.Workspace(), g, source, gen})
	return f.syncErr
}

func envelope(payload string) job.Envelope {
	return job.Envelope{JobType: "grants.sync", Payload: json.RawMessage(payload)}
}

func fixture(t *testing.T) (*fakeSvc, id.Grant, id.Workspace) {
	t.Helper()
	gid, _ := id.ParseGrant(id.Random{}.Hex())
	ws, _ := id.ParseWorkspace(id.Random{}.Hex())
	return &fakeSvc{grant: domain.Grant{ID: gid, Workspace: ws}}, gid, ws
}

func TestTheActorComesFromTheGrantRowAndNeverFromThePayload(t *testing.T) {
	svc, gid, ws := fixture(t)
	h := jobs.SyncHandler(svc)
	// A payload that tries to name a workspace is refused by the schema before anything runs.
	err := h(context.Background(), platform.JobContext{}, envelope(`{"grant_id":"`+gid.String()+`","source":"assets","expected_generation":2,"workspace_id":"`+id.Random{}.Hex()+`"}`))
	if fault.CategoryOf(err) != fault.Validation || len(svc.synced) != 0 {
		t.Fatalf("%v %v", err, svc.synced)
	}
	if err := h(context.Background(), platform.JobContext{}, envelope(`{"grant_id":"`+gid.String()+`","source":"assets","expected_generation":2}`)); err != nil {
		t.Fatal(err)
	}
	if len(svc.synced) != 1 || svc.synced[0].ws != ws || svc.synced[0].gid != gid || svc.synced[0].source != "assets" || svc.synced[0].gen != 2 {
		t.Fatalf("%+v", svc.synced)
	}
}

func TestMalformedPayloadsAreValidationFailuresAndNeverTouchTheService(t *testing.T) {
	svc, gid, _ := fixture(t)
	h := jobs.SyncHandler(svc)
	for name, payload := range map[string]string{
		"not json":            `nope`,
		"no source":           `{"grant_id":"` + gid.String() + `","expected_generation":1}`,
		"empty source":        `{"grant_id":"` + gid.String() + `","source":"","expected_generation":1}`,
		"negative generation": `{"grant_id":"` + gid.String() + `","source":"a","expected_generation":-1}`,
		"bad grant id":        `{"grant_id":"grant-1","source":"a","expected_generation":1}`,
	} {
		err := h(context.Background(), platform.JobContext{}, envelope(payload))
		if fault.CategoryOf(err) != fault.Validation {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if len(svc.synced) != 0 {
		t.Fatal("service reached")
	}
}

func TestObsoleteJobsAreDroppedNotRetried(t *testing.T) {
	for name, c := range map[string]struct {
		lookup, sync error
	}{
		"grant gone":          {domain.ErrNotFound, nil},
		"grant replaced":      {nil, domain.ErrStale},
		"grant needs consent": {nil, domain.ErrNeedsReauth},
		"workspace mismatch":  {nil, domain.ErrNotFound},
	} {
		svc, gid, _ := fixture(t)
		svc.lookupErr, svc.syncErr = c.lookup, c.sync
		payload := `{"grant_id":"` + gid.String() + `","source":"assets","expected_generation":1}`
		if err := jobs.SyncHandler(svc)(context.Background(), platform.JobContext{}, envelope(payload)); err != nil {
			t.Fatalf("%s: obsolete work must finish quietly, got %v", name, err)
		}
	}
}

func TestTemporaryFailuresAreRetriedAndOthersAreNot(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want fault.Category
	}{
		"another worker refreshes": {domain.ErrBusy, fault.TransientInfra},
		"storage down":             {domain.ErrUnavailable, fault.TransientInfra},
		"source rate limited":      {fault.New(fault.RateLimited, "slow down"), fault.RateLimited},
	} {
		svc, gid, _ := fixture(t)
		svc.syncErr = c.err
		payload := `{"grant_id":"` + gid.String() + `","source":"assets","expected_generation":1}`
		err := jobs.SyncHandler(svc)(context.Background(), platform.JobContext{}, envelope(payload))
		if fault.CategoryOf(err) != c.want {
			t.Fatalf("%s: %v (%v)", name, err, fault.CategoryOf(err))
		}
	}
	svc, gid, _ := fixture(t)
	svc.lookupErr = domain.ErrUnavailable
	payload := `{"grant_id":"` + gid.String() + `","source":"assets","expected_generation":1}`
	err := jobs.SyncHandler(svc)(context.Background(), platform.JobContext{}, envelope(payload))
	if fault.CategoryOf(err) != fault.TransientInfra || errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}

func TestRegistrationUsesTheContractedTypeAndQueue(t *testing.T) {
	svc, _, _ := fixture(t)
	reg := jobs.SyncRegistration(svc)
	if reg.Type != "grants.sync" || reg.Queue != platform.AuthRefresh || reg.Min != 1 || reg.Current != 1 || reg.Handler == nil {
		t.Fatalf("%+v", reg)
	}
}
