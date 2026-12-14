package objects

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	sy "sync"
	"testing"

	corehttp "github.com/MagaluCloud/magalu/mgc/core/http"
	"github.com/MagaluCloud/magalu/mgc/sdk/static/object_storage/common"
)

func TestRemoteCopyResults(t *testing.T) {
	for _, tc := range []struct {
		name, denied string
		workers      int
		copyOnly     bool
	}{
		{name: "move fails with parallel workers", denied: "bucket/prefix/a", workers: 2},
		{name: "move fails on first copy", denied: "bucket/prefix/a", workers: 1},
		{name: "move fails on second copy", denied: "bucket/prefix/b", workers: 1},
		{name: "move succeeds", workers: 1},
		{name: "copy-all reports failure", denied: "bucket/prefix/b", workers: 1, copyOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &syncTestStore{objects: map[string]string{"prefix/a": "a", "prefix/b": "b"}}
			ctx, cfg := syncTestContext(t, store)
			cfg.Workers = tc.workers
			var mu sy.Mutex
			copies := make(map[string]int)
			deletes := 0
			transport := syncTestTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch r.Method {
				case http.MethodPut:
					source := r.Header.Get("X-Amz-Copy-Source")
					mu.Lock()
					copies[source]++
					mu.Unlock()
					if source == tc.denied {
						w.Header().Set("Content-Type", "application/xml")
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>denied</Message></Error>")
					}
				default:
					if r.Method == http.MethodPost {
						mu.Lock()
						deletes++
						mu.Unlock()
					}
					store.serve(w, r)
				}
				return w.Result(), nil
			})
			ctx = corehttp.NewClientContext(ctx, corehttp.NewClient(transport))
			params := moveDirParams{Source: "s3://bucket/prefix/", Destination: "s3://target/", BatchSize: 1}
			var err error
			if tc.copyOnly {
				_, err = copyAll(ctx, common.CopyAllObjectsParams{Source: params.Source, Destination: params.Destination}, cfg)
			} else {
				_, err = moveDir(ctx, params, cfg)
			}
			if tc.denied != "" {
				var objectErr *common.ObjectError
				if !errors.As(err, &objectErr) || objectErr.Url.String() != "s3://"+tc.denied || !strings.Contains(err.Error(), "AccessDenied") {
					t.Fatalf("expected AccessDenied for %s, got %v", tc.denied, err)
				}
				if deletes != 0 || len(store.objects) != 2 {
					t.Fatalf("expected copy failure with source preserved, err=%v deletes=%d objects=%v", err, deletes, store.objects)
				}
			} else if err != nil || deletes != 2 || len(store.objects) != 0 {
				t.Fatalf("expected both objects moved, err=%v deletes=%d objects=%v", err, deletes, store.objects)
			}
			if copies["bucket/prefix/a"] != 1 || copies["bucket/prefix/b"] != 1 {
				t.Fatalf("expected one copy attempt per object, got %v", copies)
			}
		})
	}
}
