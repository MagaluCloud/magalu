package objects

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MagaluCloud/magalu/mgc/core/auth"
	"github.com/MagaluCloud/magalu/mgc/core/config"
	corehttp "github.com/MagaluCloud/magalu/mgc/core/http"
	"github.com/MagaluCloud/magalu/mgc/core/profile_manager"
	"github.com/MagaluCloud/magalu/mgc/core/schema"
	"github.com/MagaluCloud/magalu/mgc/sdk/static/object_storage/common"
)

type syncTestTransport func(*http.Request) (*http.Response, error)

func (f syncTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSyncDeletePreservesLocalObjectsAtPrefix(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("text"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	remote := map[string]string{"prefix/a.txt": "text", "prefix/b.txt": "text", "prefix/c.txt": "text"}
	transport := syncTestTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/xml")
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, "<ListBucketResult><IsTruncated>false</IsTruncated>")
			for k, contents := range remote {
				if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
					fmt.Fprintf(w, "<Contents><Key>%s</Key><Size>%d</Size></Contents>", k, len(contents))
				}
			}
			fmt.Fprint(w, "</ListBucketResult>")
		case http.MethodHead:
			key := strings.TrimPrefix(r.URL.Path, "/bucket/")
			contents, ok := remote[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				break
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(contents)))
			w.Header().Set("Last-Modified", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
		case http.MethodPost:
			if !r.URL.Query().Has("delete") {
				return nil, fmt.Errorf("unexpected POST: %s", r.URL)
			}
			var request struct {
				Objects []struct {
					Key string `xml:"Key"`
				} `xml:"Object"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
				return nil, err
			}
			fmt.Fprint(w, "<DeleteResult>")
			for _, object := range request.Objects {
				delete(remote, object.Key)
				fmt.Fprintf(w, "<Deleted><Key>%s</Key></Deleted>", object.Key)
			}
			fmt.Fprint(w, "</DeleteResult>")
		default:
			return nil, fmt.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		return w.Result(), nil
	})
	client := corehttp.NewClient(transport)
	pm, _ := profile_manager.NewInMemoryProfileManager()
	conf := config.New(pm)
	conf.AddTempKeyPair("apikey", "test-key", "test-secret")
	ctx := auth.NewContext(context.Background(), auth.New(nil, &client.Client, pm, conf))
	ctx = corehttp.NewClientContext(ctx, client)
	cfg := common.Config{Workers: 1, ChunkSize: 8, Region: "br-se1", NetworkConfig: config.NetworkConfig{ServerUrl: "http://test.invalid"}}

	result, err := sync(ctx, syncParams{Local: schema.URI(dir), Bucket: "s3://bucket/prefix/", BatchSize: 1000, Delete: true}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	synced := result.(syncResult)
	if synced.FilesDeleted != 1 || synced.DeletedFiles != "/prefix/b.txt" || synced.FilesUploaded != 0 {
		t.Fatalf("wanted only b.txt deleted, got %+v", synced)
	}
	if len(remote) != 2 || remote["prefix/a.txt"] != "text" || remote["prefix/c.txt"] != "text" {
		t.Fatalf("wanted a.txt and c.txt preserved, got %v", remote)
	}
}
