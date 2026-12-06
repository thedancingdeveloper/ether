package admin_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func indexerBudgetBody(name string, optional, unlimited bool, dailyLimit int) string {
	flags := ""
	if optional {
		flags += `,"optional":true`
	}
	if unlimited {
		flags += `,"unlimitedDailyLimit":true`
	}
	return `[{"id":"i1","name":"` + name + `","url":"https://idx.example.com","apiKey":"` + admin.RedactedSecret +
		`","dailyLimit":` + itoa(dailyLimit) + `,"dailyGrabs":0,"priority":0,"enabled":true,"movieCategories":null,"tvCategories":null` + flags + `}]`
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// Changing an indexer's optional flag, unlimited flag or daily limit makes
// budget-deferred library jobs runnable at once; other edits leave them.
func TestIndexerBudgetChangeReleasesBudgetDeferredJobs(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		wantRelease bool
	}{
		{"mark optional", indexerBudgetBody("Idx", true, false, 0), true},
		{"unlimited daily limit", indexerBudgetBody("Idx", false, true, 0), true},
		{"raise daily limit", indexerBudgetBody("Idx", false, false, 500), true},
		{"rename only", indexerBudgetBody("Renamed", false, false, 0), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := newAIOLibClock()
			aioStore, err := aiolib.NewStore(store.OpenTest(t), clk.now)
			if err != nil {
				t.Fatal(err)
			}
			cfgStore := newStore(t, func(c *config.Config) {
				seededConfig(c)
				c.SetupComplete = true
				c.Indexers[0].DailyLimit = 100
			})
			worker, err := aiolib.NewQueueWorker(aiolib.QueueWorkerDeps{
				Store:     aioStore,
				Indexers:  aiolib.StaticIndexers(),
				Validator: &stubValidator{},
				NZBStore:  newStubNZBStore(),
			}, aiolib.QueueWorkerOptions{Now: clk.now})
			if err != nil {
				t.Fatal(err)
			}
			h := admin.NewHandler(admin.Deps{
				Config:       cfgStore,
				IsOwnerToken: storedOwner(cfgStore),
				AIOLibrary:   &admin.AIOLibraryDeps{Store: aioStore, Worker: worker, Now: clk.now},
			})

			if _, _, err := aioStore.Enqueue(ctx, 4242, 0, 0, aiolib.ReasonInitial, 0); err != nil {
				t.Fatal(err)
			}
			job, err := aioStore.ClaimNext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			far := clk.now().Add(20 * 3600 * 1e9).Unix()
			if err := aioStore.Defer(ctx, job.ID, "indexer background budget exhausted (Idx: aiolib daily cap)", far); err != nil {
				t.Fatal(err)
			}

			body := strings.Replace(tc.body, `"dailyLimit":0`, `"dailyLimit":100`, 1)
			if tc.name == "unlimited daily limit" {
				body = tc.body // an unlimited indexer must have no daily limit
			}
			r := req(http.MethodPut, "/ether/api/config/indexers", body)
			r.Header.Set("Authorization", "Bearer "+ownerToken)
			rec := serve(h, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("PUT indexers: %d %s", rec.Code, rec.Body)
			}
			got, err := aioStore.GetQueueItem(ctx, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantRelease && (got.NotBefore != 0 || got.LastError != "") {
				t.Fatalf("job still deferred: not_before=%d last_error=%q", got.NotBefore, got.LastError)
			}
			if !tc.wantRelease && got.NotBefore != far {
				t.Fatalf("unrelated edit released the job: not_before=%d", got.NotBefore)
			}
		})
	}
}
