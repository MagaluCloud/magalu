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
	batchSizes   []int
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
			delete(s.objects, object.Key)
			fmt.Fprintf(w, "<Deleted><Key>%s</Key></Deleted>", object.Key)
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
