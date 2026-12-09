package objects

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	sy "sync"
	"testing"
	"time"

	"github.com/MagaluCloud/magalu/mgc/core/auth"
	"github.com/MagaluCloud/magalu/mgc/core/config"
	corehttp "github.com/MagaluCloud/magalu/mgc/core/http"
	"github.com/MagaluCloud/magalu/mgc/core/profile_manager"
	schema "github.com/MagaluCloud/magalu/mgc/core/schema"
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
		q := r.URL.Query()
		keys := []string{}
		for k := range s.objects {
			if strings.HasPrefix(k, q.Get("prefix")) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		start, _ := strconv.Atoi(q.Get("continuation-token"))
		limit, _ := strconv.Atoi(q.Get("max-keys"))
		end := min(start+limit, len(keys))
		fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%t</IsTruncated><NextContinuationToken>%d</NextContinuationToken>", end < len(keys), end)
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
				value, err := sync(ctx, syncParams{Local: schema.URI(local), Bucket: schema.URI(destination), BatchSize: 1000, Delete: true}, cfg)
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

func TestSyncRepeatedInvocations(t *testing.T) {
	dir := t.TempDir()
	for _, file := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("text"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store := &syncTestStore{objects: map[string]string{}}
	ctx, cfg := syncTestContext(t, store)
	for _, want := range []int{2, 0} {
		value, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", BatchSize: 1000}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := value.(syncResult).FilesUploaded; got != want {
			t.Fatalf("uploaded=%d, want %d", got, want)
		}
	}
}

func TestSyncRejectsInvalidBatchBeforeRequests(t *testing.T) {
	for _, batch := range []int{-1, 0, 1001} {
		store := &syncTestStore{objects: map[string]string{}}
		ctx, cfg := syncTestContext(t, store)
		_, err := sync(ctx, syncParams{Local: schema.URI(t.TempDir()), Bucket: "bucket/", BatchSize: batch, Delete: true}, cfg)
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
			value, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", BatchSize: tc.batch, Delete: tc.delete}, cfg)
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
				value, err = sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", BatchSize: tc.batch, Delete: true}, cfg)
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
			value, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "bucket/prefix/", BatchSize: 1000, Delete: true}, cfg)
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
