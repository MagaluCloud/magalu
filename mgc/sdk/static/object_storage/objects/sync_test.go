package objects

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	sy "sync"
	"testing"
	"time"

	"github.com/pterm/pterm"

	"github.com/MagaluCloud/magalu/mgc/core"
	"github.com/MagaluCloud/magalu/mgc/core/auth"
	"github.com/MagaluCloud/magalu/mgc/core/config"
	corehttp "github.com/MagaluCloud/magalu/mgc/core/http"
	"github.com/MagaluCloud/magalu/mgc/core/profile_manager"
	schema "github.com/MagaluCloud/magalu/mgc/core/schema"
	"github.com/MagaluCloud/magalu/mgc/sdk/openapi"
	"github.com/MagaluCloud/magalu/mgc/sdk/static/object_storage/common"
)

type syncTestTransport func(*http.Request) (*http.Response, error)

func (f syncTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type syncTestStore struct {
	mu           sy.Mutex
	objects      map[string]string
	lists, heads int
	puts         int
	deleted      []string
	batchSizes   []int
	omitFromList string
	listErrorAt  int
	laterPages   []string
	cancelPage2  context.CancelFunc
	unsorted     bool
	listPrefix   bool
	listOutside  bool
	deleteError  bool
	deleteStatus int
}

func (s *syncTestStore) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	key := strings.TrimPrefix(r.URL.Path, "/bucket/")
	switch r.Method {
	case http.MethodGet:
		s.lists++
		if s.lists == s.listErrorAt {
			http.Error(w, "list failed", http.StatusServiceUnavailable)
			return
		}
		if s.lists == 2 && s.cancelPage2 != nil {
			s.cancelPage2()
		}
		if page := s.lists - 2; page >= 0 && page < len(s.laterPages) {
			fmt.Fprint(w, s.laterPages[page])
			return
		}
		q := r.URL.Query()
		keys := []string{}
		for k := range s.objects {
			if k == s.omitFromList {
				continue
			}
			if s.listOutside || strings.HasPrefix(k, q.Get("prefix")) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		if s.unsorted {
			keys[len(keys)-2], keys[len(keys)-1] = keys[len(keys)-1], keys[len(keys)-2]
		}
		start, _ := strconv.Atoi(q.Get("continuation-token"))
		limit, _ := strconv.Atoi(q.Get("max-keys"))
		end := min(start+limit, len(keys))
		if start > 0 {
			fmt.Fprint(w, "\uFEFF")
		}
		fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%t</IsTruncated><NextContinuationToken>%d</NextContinuationToken>", end < len(keys), end)
		if s.listPrefix {
			fmt.Fprint(w, "<CommonPrefixes><Prefix>unexpected/</Prefix></CommonPrefixes>")
		}
		for _, k := range keys[start:end] {
			fmt.Fprintf(w, "<Contents><Key>%s</Key><Size>%d</Size></Contents>", k, len(s.objects[k]))
		}
		fmt.Fprint(w, "</ListBucketResult>")
	case http.MethodHead:
		s.heads++
		value, ok := s.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(value)))
		w.Header().Set("Last-Modified", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		s.objects[key] = string(body)
		s.puts++
	case http.MethodPost:
		if s.deleteStatus != 0 {
			w.WriteHeader(s.deleteStatus)
			fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
			return
		}
		if !r.URL.Query().Has("delete") {
			http.Error(w, "missing delete query", 400)
			return
		}
		var request struct {
			Objects []struct {
				Key string `xml:"Key"`
			} `xml:"Object"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		s.batchSizes = append(s.batchSizes, len(request.Objects))
		fmt.Fprint(w, "<DeleteResult>")
		for _, object := range request.Objects {
			s.deleted = append(s.deleted, object.Key)
			if s.deleteError {
				fmt.Fprintf(w, "<Error><Key>%s</Key><Code>AccessDenied</Code><Message>denied</Message></Error>", object.Key)
			} else {
				delete(s.objects, object.Key)
				fmt.Fprintf(w, "<Deleted><Key>%s</Key></Deleted>", object.Key)
			}
		}
		fmt.Fprint(w, "</DeleteResult>")
	default:
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}
}

func syncTestContext(t *testing.T, store *syncTestStore) (context.Context, common.Config) {
	t.Helper()
	transport := syncTestTransport(func(r *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		store.serve(recorder, r)
		return recorder.Result(), nil
	})
	client := corehttp.NewClient(corehttp.NewDefaultClientLogger(transport))
	pm, _ := profile_manager.NewInMemoryProfileManager()
	conf := config.New(pm)
	conf.AddTempKeyPair("apikey", "test-key", "test-secret")
	a := auth.New(nil, &client.Client, pm, conf)
	ctx := auth.NewContext(context.Background(), a)
	ctx = corehttp.NewClientContext(ctx, client)
	return ctx, common.Config{Workers: 2, ChunkSize: 8, Region: "br-se1", NetworkConfig: config.NetworkConfig{ServerUrl: "http://test.invalid"}}
}

func TestSyncPreservesLocalObjects(t *testing.T) {
	for _, destination := range []string{"bucket", "bucket/", "bucket/prefix", "bucket/prefix/", "s3://bucket/prefix/"} {
		for _, relative := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/relative=%t", destination, relative), func(t *testing.T) {
				dir := t.TempDir()
				if err := os.Mkdir(filepath.Join(dir, "a"), 0700); err != nil {
					t.Fatal(err)
				}
				prefix := ""
				if strings.Contains(destination, "prefix") {
					prefix = "prefix/"
				}
				store := &syncTestStore{objects: map[string]string{}}
				for _, name := range []string{"a.txt", "b.txt", "a/c.txt"} {
					store.objects[prefix+name] = "text"
					if name != "b.txt" {
						if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte("text"), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				local := dir + string(os.PathSeparator)
				if relative {
					wd, err := os.Getwd()
					if err != nil {
						t.Fatal(err)
					}
					local, err = filepath.Rel(wd, dir)
					if err != nil {
						t.Fatal(err)
					}
				}
				ctx, cfg := syncTestContext(t, store)
				value, err := sync(ctx, syncParams{Local: schema.URI(local), Bucket: schema.URI(destination), Delete: true}, cfg)
				if err != nil {
					t.Fatal(err)
				}
				result := value.(syncResult)
				if result.FilesDeleted != 1 || result.DeletedFiles != "/"+prefix+"b.txt" || len(store.objects) != 2 {
					t.Fatalf("unexpected result: %+v, objects=%v", result, store.objects)
				}
				if result.FilesUploaded != 0 || len(store.deleted) != 1 || store.deleted[0] != prefix+"b.txt" {
					t.Fatalf("unexpected result: %+v, deletions=%v", result, store.deleted)
				}
			})
		}
	}
}

func TestSyncChecksHeadWhenListOmitsNewerObject(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	const key = "prefix/a.txt"
	store := &syncTestStore{objects: map[string]string{key: "new"}, omitFromList: key}
	ctx, cfg := syncTestContext(t, store)
	_, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", Delete: true}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if store.lists != 1 || store.heads != 1 || store.puts != 0 || store.objects[key] != "new" {
		t.Fatalf("LIST=%d HEAD=%d PUT=%d objects=%v", store.lists, store.heads, store.puts, store.objects)
	}
}

func TestSyncRepeatedInvocations(t *testing.T) {
	dir := t.TempDir()
	for _, file := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("text"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store := &syncTestStore{objects: map[string]string{}, listErrorAt: 1}
	ctx, cfg := syncTestContext(t, store)
	for _, want := range []int{2, 0} {
		value, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/"}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := value.(syncResult).FilesUploaded; got != want {
			t.Fatalf("uploaded=%d, want %d", got, want)
		}
	}
	if store.lists != 0 || store.heads != 4 {
		t.Fatalf("expected four HEADs and no LIST, got HEAD=%d LIST=%d", store.heads, store.lists)
	}
}

func TestSyncWithoutDeleteContinuesAfterInvalidFilename(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "\x01\xff.txt"), []byte("invalid"), 0600); err != nil {
		t.Skipf("filesystem rejected an invalid UTF-8 filename: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "valid.txt"), []byte("valid"), 0600); err != nil {
		t.Fatal(err)
	}

	store := &syncTestStore{objects: map[string]string{}}
	ctx, cfg := syncTestContext(t, store)
	_, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/"}, cfg)
	if err == nil || !strings.Contains(err.Error(), "1 of 2 file(s) failed to sync") {
		t.Fatalf("expected invalid filename error, got %v", err)
	}
	if store.lists != 0 || store.puts != 1 || store.objects["prefix/valid.txt"] != "valid" {
		t.Fatalf("expected valid file to sync, got LIST=%d PUT=%d objects=%v", store.lists, store.puts, store.objects)
	}
}

func TestSyncMissingLocalPath(t *testing.T) {
	store := &syncTestStore{objects: map[string]string{"prefix/a.txt": "keep"}}
	ctx, cfg := syncTestContext(t, store)
	local := schema.URI(filepath.Join(t.TempDir(), "missing"))
	result, err := sync(ctx, syncParams{Local: local, Bucket: "bucket/prefix/", Delete: true}, cfg)
	if !errors.Is(err, os.ErrNotExist) || result != nil {
		t.Fatalf("expected a missing directory error and no result, got result=%v err=%v", result, err)
	}
	if store.lists != 0 || store.heads != 0 || store.puts != 0 || len(store.batchSizes) != 0 {
		t.Fatalf("unexpected storage requests: lists=%d heads=%d puts=%d batches=%v", store.lists, store.heads, store.puts, store.batchSizes)
	}
}

func TestSyncAbortsOnInventoryFailure(t *testing.T) {
	for _, transportError := range []bool{false, true} {
		t.Run(fmt.Sprint(transportError), func(t *testing.T) {
			store := &syncTestStore{objects: map[string]string{}, listErrorAt: 1}
			ctx, cfg := syncTestContext(t, store)
			if transportError {
				ctx = corehttp.NewClientContext(ctx, corehttp.NewClient(syncTestTransport(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("transport failed") })))
			}
			ctx = openapi.WithRawOutputFlag(ctx, false)
			before := len(pterm.ActiveProgressBarPrinters)
			t.Cleanup(func() {
				for _, bar := range pterm.ActiveProgressBarPrinters[before:] {
					_, _ = bar.Stop()
				}
				pterm.ActiveProgressBarPrinters = pterm.ActiveProgressBarPrinters[:before]
			})
			_, err := sync(ctx, syncParams{Local: schema.URI(t.TempDir()), Bucket: "bucket/prefix/", Delete: true}, cfg)
			if err == nil {
				t.Fatal("expected inventory failure")
			}
			if len(pterm.ActiveProgressBarPrinters) != before+1 || pterm.ActiveProgressBarPrinters[before].IsActive {
				t.Fatal("progress bar was not started and stopped on inventory failure")
			}
		})
	}
}

func TestSyncExecutorBatchSize(t *testing.T) {
	for _, tc := range []struct {
		name         string
		delete, zero bool
	}{
		{name: "omitted without delete"},
		{name: "omitted with delete", delete: true},
		{name: "explicit zero", delete: true, zero: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &syncTestStore{objects: pagedSyncTestObjects()}
			ctx, _ := syncTestContext(t, store)
			params := core.Parameters{"local": t.TempDir(), "bucket": "bucket/prefix/", "delete": tc.delete}
			if tc.zero {
				params["batch_size"] = 0
			}
			_, err := getSync().Execute(ctx, params, core.Configs{"workers": 1, "region": "br-se1"})
			if tc.zero {
				if err == nil || store.lists != 0 {
					t.Fatalf("expected zero to fail before LIST, err=%v lists=%d", err, store.lists)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.delete && !slices.Equal(store.batchSizes, []int{1000, 1}) {
				t.Fatalf("expected batches of 1000 and 1, got %v", store.batchSizes)
			}
		})
	}
}

func TestSyncExecutorRequiresWorkersBeforeListing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	store := &syncTestStore{objects: map[string]string{"prefix/old.txt": "old"}}
	ctx, _ := syncTestContext(t, store)
	params := core.Parameters{"local": dir, "bucket": "bucket/prefix/", "delete": true}
	_, err := getSync().Execute(ctx, params, core.Configs{"region": "br-se1", "chunkSize": 8})
	var usageErr core.UsageError
	if !errors.As(err, &usageErr) || !strings.Contains(err.Error(), "workers") || store.lists != 0 {
		t.Fatalf("expected missing workers to fail before LIST, err=%v lists=%d", err, store.lists)
	}
}

func TestSyncRejectsInvalidBatchBeforeRequests(t *testing.T) {
	for _, batch := range []int{-1, 0, 1001} {
		store := &syncTestStore{objects: map[string]string{}}
		ctx, cfg := syncTestContext(t, store)
		_, err := sync(ctx, syncParams{Local: schema.URI(t.TempDir()), Bucket: "bucket/", BatchSize: &batch, Delete: true}, cfg)
		if err == nil || store.lists != 0 {
			t.Fatalf("batch=%d error=%v list requests=%d", batch, err, store.lists)
		}
	}
}

func TestSyncDeletionResults(t *testing.T) {
	for _, tc := range []struct {
		name                string
		delete, deleteError bool
		deleteStatus        int
		workers, batch      int
	}{
		{name: "without delete", workers: 1, batch: 1000},
		{name: "delete worker 1", delete: true, workers: 1, batch: 1000},
		{name: "delete workers 2", delete: true, workers: 2, batch: 1},
		{name: "HTTP error", delete: true, deleteStatus: 403, workers: 2, batch: 1000},
		{name: "HTTP 200 with object error", delete: true, deleteError: true, workers: 2, batch: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("text"), 0600); err != nil {
				t.Fatal(err)
			}
			store := &syncTestStore{objects: map[string]string{"prefix/a.txt": "text", "prefix/b.txt": "text", "prefix/c.txt": "text"}, deleteError: tc.deleteError, deleteStatus: tc.deleteStatus}
			ctx, cfg := syncTestContext(t, store)
			cfg.Workers = tc.workers
			value, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", BatchSize: &tc.batch, Delete: tc.delete}, cfg)
			if tc.deleteError || tc.deleteStatus != 0 {
				if err == nil || value != nil || !strings.Contains(err.Error(), "AccessDenied") {
					t.Fatalf("value=%v error=%v", value, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			result := value.(syncResult)
			wantDeleted := 0
			if tc.delete {
				wantDeleted = 2
			}
			if result.FilesDeleted != wantDeleted || result.FilesUploaded != 0 || result.Deleted != tc.delete {
				t.Fatalf("unexpected result: %+v", result)
			}
			if !tc.delete && (result.DeletedFiles != "" || len(store.deleted) != 0) {
				t.Fatalf("reported or attempted deletions without --delete: %+v", result)
			}
			if tc.delete {
				deletedFiles := strings.Split(result.DeletedFiles, ", ")
				sort.Strings(deletedFiles)
				if strings.Join(deletedFiles, ", ") != "/prefix/b.txt, /prefix/c.txt" {
					t.Fatalf("unexpected deleted files: %q", result.DeletedFiles)
				}
			}
			if _, ok := store.objects["prefix/a.txt"]; !ok {
				t.Fatal("deleted local file a.txt")
			}
			// The next run must neither upload nor delete unchanged objects.
			if tc.delete {
				value, err = sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", BatchSize: &tc.batch, Delete: true}, cfg)
				if err != nil {
					t.Fatal(err)
				}
				next := value.(syncResult)
				if next.FilesDeleted != 0 || next.FilesUploaded != 0 {
					t.Fatalf("nonempty repeated sync: %+v", next)
				}
			}
		})
	}
}

func TestSyncConcurrentInvocations(t *testing.T) {
	for _, name := range []string{"first", "second"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			store := &syncTestStore{objects: map[string]string{"prefix/old.txt": "remove"}}
			for i := 0; i < 40; i++ {
				file := fmt.Sprintf("%02d.txt", i)
				if err := os.WriteFile(filepath.Join(dir, file), []byte("text"), 0600); err != nil {
					t.Fatal(err)
				}
				store.objects["prefix/"+file] = "text"
			}
			ctx, cfg := syncTestContext(t, store)
			cfg.Workers = 5
			value, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", Delete: true}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			result := value.(syncResult)
			if result.FilesDeleted != 1 || result.FilesUploaded != 0 || len(store.objects) != 40 {
				t.Fatalf("unexpected result: %+v, objects=%d", result, len(store.objects))
			}
		})
	}
}

func TestSyncDeletesAcrossPages(t *testing.T) {
	batch := 500
	store := &syncTestStore{objects: pagedSyncTestObjects()}
	store.objects["outside.txt"] = "keep"
	dir := t.TempDir()
	for name, content := range map[string]string{"0999.txt": "text", "1000.txt": "changed", "1001.txt": "new"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cfg := syncTestContext(t, store)
	value, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", BatchSize: &batch, Delete: true}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	result := value.(syncResult)
	if result.FilesDeleted != 999 || result.FilesUploaded != 2 || store.lists != 2 || len(store.deleted) != 999 || store.heads != 3 {
		t.Fatalf("deleted=%d uploaded=%d lists=%d sent=%d heads=%d", result.FilesDeleted, result.FilesUploaded, store.lists, len(store.deleted), store.heads)
	}
	if len(store.objects) != 4 || store.objects["outside.txt"] != "keep" || store.objects["prefix/0999.txt"] != "text" || store.objects["prefix/1000.txt"] != "changed" || store.objects["prefix/1001.txt"] != "new" {
		t.Fatalf("unexpected remaining objects: %v", store.objects)
	}
}

func TestSyncRejectsIncompleteOrUnsortedListings(t *testing.T) {
	batch := 500
	for _, tc := range []struct {
		name        string
		listErrorAt int
		laterPages  []string
		cancelPage2 bool
		unsorted    bool
		listPrefix  bool
		listOutside bool
		wantLists   int
		wantError   string
	}{
		{name: "second page failed", listErrorAt: 2, wantLists: 2, wantError: "503"},
		{name: "invalid second page envelope", laterPages: []string{"<Error/>"}, wantLists: 2, wantError: "ListBucketResult"},
		{name: "invalid XML before page", laterPages: []string{"garbage<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>"}, wantLists: 2, wantError: "ListBucketResult"},
		{name: "invalid XML after page", laterPages: []string{"<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult><"}, wantLists: 2, wantError: "ListBucketResult"},
		{name: "missing truncation flag", laterPages: []string{"<ListBucketResult/>"}, wantLists: 2, wantError: "incomplete ListBucketResult"},
		{name: "empty truncation flag", laterPages: []string{"<ListBucketResult><IsTruncated/></ListBucketResult>"}, wantLists: 2, wantError: "incomplete ListBucketResult"},
		{name: "missing continuation token", laterPages: []string{"<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>"}, wantLists: 2, wantError: "continuation token"},
		{name: "repeated continuation token", laterPages: []string{emptyTruncatedSyncPage("1000")}, wantLists: 2, wantError: "continuation token"},
		{name: "cycle of empty pages", laterPages: []string{emptyTruncatedSyncPage("A"), emptyTruncatedSyncPage("B"), emptyTruncatedSyncPage("A")}, wantLists: 4, wantError: "continuation token"},
		{name: "cancellation during second page", cancelPage2: true, wantLists: 2, wantError: "context canceled"},
		{name: "keys out of order across pages", unsorted: true, wantLists: 2, wantError: "not strictly sorted"},
		{name: "unexpected common prefix", listPrefix: true, wantLists: 1, wantError: "expected an object"},
		{name: "key outside prefix", listOutside: true, wantLists: 1, wantError: "outside destination prefix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &syncTestStore{objects: pagedSyncTestObjects(), listErrorAt: tc.listErrorAt, laterPages: tc.laterPages, unsorted: tc.unsorted, listPrefix: tc.listPrefix, listOutside: tc.listOutside}
			store.objects["outside.txt"] = "keep"
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cfg := syncTestContext(t, store)
			if tc.cancelPage2 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				store.cancelPage2 = cancel
			}
			_, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", BatchSize: &batch, Delete: true}, cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected %s, got %v", tc.wantError, err)
			}
			if store.lists != tc.wantLists || len(store.deleted) != 0 || store.puts != 0 {
				t.Fatalf("unexpected requests: LIST=%d PUT=%d DELETE objects=%d", store.lists, store.puts, len(store.deleted))
			}
		})
	}
}

func emptyTruncatedSyncPage(token string) string {
	return "<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>" + token + "</NextContinuationToken></ListBucketResult>"
}

func TestSyncRejectsAmbiguousDestinationsWithDelete(t *testing.T) {
	for _, bucket := range []schema.URI{
		"bucket/#backup/", "s3://bucket/?backup/", "bucket/prefix#", "bucket/prefix?",
		"bucket/%2F", "bucket/%2f/", "bucket/%2Fkeep/", "s3://bucket/keep%2Fsub/",
	} {
		t.Run(bucket.String(), func(t *testing.T) {
			store := &syncTestStore{objects: map[string]string{"outside.txt": "keep", "keep/sub/a.txt": "keep"}}
			ctx, cfg := syncTestContext(t, store)
			_, err := sync(ctx, syncParams{Local: schema.URI(t.TempDir()), Bucket: bucket, Delete: true}, cfg)
			var usageErr core.UsageError
			if !errors.As(err, &usageErr) || store.lists != 0 || len(store.deleted) != 0 {
				t.Fatalf("expected rejection before LIST, err=%v lists=%d deleted=%v", err, store.lists, store.deleted)
			}
			if _, err := sync(ctx, syncParams{Local: schema.URI(t.TempDir()), Bucket: bucket}, cfg); err != nil {
				t.Fatalf("without --delete: %v", err)
			}
		})
	}
}

func TestSyncPreservesEscapedDestination(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ação 1.txt"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	store := &syncTestStore{objects: map[string]string{"#?/ação 1.txt": "new", "outside.txt": "keep"}}
	ctx, cfg := syncTestContext(t, store)
	_, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/%23%3F/", Delete: true}, cfg)
	if err != nil || store.heads != 1 || store.puts != 0 || len(store.deleted) != 0 {
		t.Fatalf("err=%v HEAD=%d PUT=%d deleted=%v", err, store.heads, store.puts, store.deleted)
	}
}

func TestSyncRejectsAmbiguousLocalKeys(t *testing.T) {
	for _, tc := range []struct {
		name, bucket, remote, wantError string
		files                           []string
	}{
		{name: "key outside destination prefix", files: []string{"a.txt"}, bucket: "bucket/prefix//sub/", remote: "prefix//sub/a.txt", wantError: "outside destination prefix"},
		{name: "key changes in HTTP request", files: []string{"a%2F..%2Fx.txt"}, bucket: "bucket/prefix/", remote: "prefix/x.txt", wantError: "ambiguous destination key"},
		{name: "encoded filename at root", files: []string{"%61.txt"}, bucket: "bucket/", remote: "%61.txt", wantError: "ambiguous destination key"},
		{name: "encoded slash", files: []string{"a%2Fb.txt"}, bucket: "bucket/prefix/", remote: "prefix/a%2Fb.txt", wantError: "ambiguous destination key"},
		{name: "invalid escape", files: []string{"100%.txt"}, bucket: "bucket/", remote: "100%.txt", wantError: "ambiguous destination key"},
		{name: "two files map to the same key", files: []string{"a.txt", "%61.txt"}, bucket: "bucket/prefix/", remote: "prefix/a.txt", wantError: "same destination key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, file := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, file), []byte("text"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			store := &syncTestStore{objects: map[string]string{tc.remote: "text"}}
			ctx, cfg := syncTestContext(t, store)
			_, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: schema.URI(tc.bucket), Delete: true}, cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected %s, got %v", tc.wantError, err)
			}
			if store.lists != 0 || store.heads != 0 || store.puts != 0 || len(store.deleted) != 0 {
				t.Fatalf("unexpected requests: LIST=%d HEAD=%d PUT=%d DELETE objects=%d", store.lists, store.heads, store.puts, len(store.deleted))
			}
		})
	}
}

func pagedSyncTestObjects() map[string]string {
	objects := make(map[string]string, 1001)
	for i := 0; i < 1001; i++ {
		objects[fmt.Sprintf("prefix/%04d.txt", i)] = "text"
	}
	return objects
}
