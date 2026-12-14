package objects

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	sy "sync"
	"time"

	"github.com/MagaluCloud/magalu/mgc/core"
	"github.com/MagaluCloud/magalu/mgc/core/pipeline"
	mgcSchemaPkg "github.com/MagaluCloud/magalu/mgc/core/schema"
	"github.com/MagaluCloud/magalu/mgc/core/utils"
	"github.com/MagaluCloud/magalu/mgc/sdk/openapi"
	"github.com/MagaluCloud/magalu/mgc/sdk/static/object_storage/common"
	"github.com/pterm/pterm"
)

type UploadCounter struct {
	mu sy.Mutex
	v  uint64
}

type fileSyncStats struct {
	SourceLength  int64
	SourceModTime int64
	Etag          string
}

type syncParams struct {
	Local     mgcSchemaPkg.URI `json:"local" jsonschema:"description=Local path,example=./" mgc:"positional"`
	Bucket    mgcSchemaPkg.URI `json:"bucket" jsonschema:"description=Bucket path,example=my-bucket/dir/" mgc:"positional"`
	Delete    bool             `json:"delete,omitempty" jsonschema:"description=Deletes any item at the bucket not present on the local,default=false"`
	BatchSize *int             `json:"batch_size,omitempty" jsonschema:"description=Limit of items per batch to delete,default=1000,minimum=1,maximum=1000,required" example:"1000"`
}

type syncResult struct {
	Source        mgcSchemaPkg.URI `json:"src" jsonschema:"description=Source path to sync the remote with,example=./" mgc:"positional"`
	Destination   mgcSchemaPkg.URI `json:"dst" jsonschema:"description=Full destination path to sync with the source path,example=s3://my-bucket/dir/" mgc:"positional"`
	FilesDeleted  int              `json:"deleted"`
	FilesUploaded int              `json:"uploaded"`
	Deleted       bool             `json:"hasDeleted"`
	DeletedFiles  string           `json:"deletedFiles"`
}

var getSync = utils.NewLazyLoader[core.Executor](func() core.Executor {
	executor := core.NewStaticExecute(
		core.DescriptorSpec{
			Name:        "sync",
			Summary:     "Synchronizes a local path with a bucket",
			Description: "This command uploads any file from the local path to the bucket if it is not already present or has modified time changed.",
		},
		sync,
	)

	return core.NewExecuteResultOutputOptions(executor, func(exec core.Executor, result core.Result) string {
		return "template={{if and (eq .deleted 0) (eq .uploaded 0)}}Already Synced{{- else}}" +
			"Synced files from {{.src}} to {{.dst}}\n- {{.uploaded}} files uploaded\n- {{if .hasDeleted}}{{.deleted}} files deleted\n\nDeleted files:\n-{{.deletedFiles}}{{- else}}{{.deleted}} files to be deleted with the --delete parameter{{- end}}{{- end}}\n"
	})
})

type syncFile struct {
	source       mgcSchemaPkg.URI
	destination  mgcSchemaPkg.URI
	key          string
	relativePath string
	err          error
}

func sync(ctx context.Context, params syncParams, cfg common.Config) (result core.Value, err error) {
	batchSize := common.MaxBatchSize
	if params.BatchSize != nil {
		batchSize = *params.BatchSize
	}
	if batchSize < common.MinBatchSize || batchSize > common.MaxBatchSize {
		return nil, core.UsageError{Err: fmt.Errorf("invalid item limit per request BatchSize, must not be lower than %d and must not be higher than %d: %d", common.MinBatchSize, common.MaxBatchSize, batchSize)}
	}
	if cfg.Workers < 1 {
		return nil, core.UsageError{Err: fmt.Errorf("workers must be at least 1, got %d", cfg.Workers)}
	}
	if params.Delete && strings.ContainsAny(params.Bucket.String(), "?#") {
		return nil, core.UsageError{Err: fmt.Errorf("sync destination cannot contain unescaped '?' or '#' when using --delete")}
	}
	if params.Delete && strings.Contains(strings.ToLower(params.Bucket.String()), "%2f") {
		return nil, core.UsageError{Err: fmt.Errorf("sync destination cannot contain encoded slashes when using --delete")}
	}
	if !strings.HasPrefix(string(params.Bucket), common.URIPrefix) {
		logger().Debugw("Bucket path missing prefix, adding prefix")
		params.Bucket = common.URIPrefix + params.Bucket
	}

	if strings.HasPrefix(string(params.Local), common.URIPrefix) {
		return nil, fmt.Errorf("local cannot be an bucket! To copy or move between buckets, use \"mgc object-storage objects copy/move\"")
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	basePath, err := common.GetAbsSystemURI(params.Local)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(basePath.String())
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("local path must be a folder")
	}

	paths, err := walkDir(ctx, basePath.String(), false, nil)
	if err != nil {
		return nil, err
	}
	files := prepareSyncFiles(basePath, params.Bucket, paths)

	progressBar := pterm.DefaultProgressbar.
		WithTotal(len(files)).
		WithTitle("Syncing files").
		WithRemoveWhenDone(true)

	if !openapi.GetRawOutputFlag(ctx) {
		progressBar, _ = progressBar.Start()
		defer func() { _, _ = progressBar.Stop() }()
	}

	var deletedFiles []string
	if params.Delete {
		deletedFiles, err = planSyncDeletes(ctx, params.Bucket, cfg, files)
		if err != nil {
			return nil, err
		}
	}

	uploaded, err := processSyncFiles(ctx, cfg, files, progressBar)
	if err != nil {
		return nil, err
	}

	_, _ = progressBar.Stop()

	var deletedFileList string
	if len(deletedFiles) > 0 {
		delOb := common.DeleteObjectsParams{
			Destination: params.Bucket,
			ToDelete:    bucketObjectsToWalkDirEntry(ctx, deletedFiles),
			BatchSize:   batchSize,
		}
		err = common.DeleteObjects(ctx, delOb, cfg)
		if err != nil {
			logger().Debugw("error deleting objects", "error", err)
		}
		deletedFileList = "/" + strings.Join(deletedFiles, ", /")
	}

	return syncResult{
		Source:        params.Local,
		Destination:   params.Bucket,
		FilesDeleted:  len(deletedFiles),
		FilesUploaded: uploaded,
		Deleted:       len(deletedFiles) > 0,
		DeletedFiles:  deletedFileList,
	}, nil
}

func bucketObjectsToWalkDirEntry(ctx context.Context, bucketObjects []string) <-chan pipeline.WalkDirEntry {
	out := make(chan pipeline.WalkDirEntry)
	go func() {
		defer close(out)
		for _, obj := range bucketObjects {
			entry := pipeline.NewSimpleWalkDirEntry(obj, &common.BucketContent{Key: obj}, nil)
			select {
			case out <- entry:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

func prepareSyncFiles(basePath, destination mgcSchemaPkg.URI, paths []string) []syncFile {
	files := make([]syncFile, 0, len(paths))
	for _, file := range paths {
		pathWithFolder := strings.TrimPrefix(file, basePath.String())
		fixedPath, converted, err := common.FixFilenameEncoding(pathWithFolder)
		if err != nil {
			files = append(files, syncFile{err: &common.ObjectError{Url: mgcSchemaPkg.URI(pathWithFolder), Err: fmt.Errorf("skipping file: %w", err)}})
			continue
		}
		if converted {
			logger().Warnw("converted filename encoding for sync", "original", pathWithFolder, "converted", fixedPath)
		}
		dst := destination.JoinPath(fixedPath)
		files = append(files, syncFile{
			source:       mgcSchemaPkg.URI(file),
			destination:  dst,
			key:          dst.Path(),
			relativePath: strings.TrimPrefix(fixedPath, "/"),
		})
	}
	return files
}

func planSyncDeletes(ctx context.Context, destination mgcSchemaPkg.URI, cfg common.Config, files []syncFile) ([]string, error) {
	prefix := destination.Path()
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].key < files[j].key })
	for i, file := range files {
		if file.err != nil {
			return nil, file.err
		}
		relativeKey, inPrefix := strings.CutPrefix(file.key, prefix)
		if !inPrefix {
			return nil, fmt.Errorf("local file %q maps to key %q outside destination prefix %q", file.source, file.key, prefix)
		}
		if i+1 < len(files) && files[i+1].key == file.key {
			return nil, fmt.Errorf("local files %q and %q map to the same destination key %q", file.source, files[i+1].source, file.key)
		}
		// JoinPath can decode local names, and HEAD and PUT join the key into a URL again.
		requestKey, err := url.PathUnescape(path.Clean(file.key))
		if relativeKey != file.relativePath || err != nil || requestKey != file.key {
			return nil, fmt.Errorf("local file %q maps to ambiguous destination key %q", file.source, file.key)
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dirBucketFiles := common.ListGenerator(ctx, common.ListObjectsParams{
		Destination:   destination,
		Recursive:     true,
		ValidatePages: true,
		PaginationParams: common.PaginationParams{
			MaxItems: math.MaxInt,
		},
	}, cfg, nil)

	var deletedFiles []string
	var previousKey string
	nextLocal := 0
	for entry := range dirBucketFiles {
		if err := entry.Err(); err != nil {
			return nil, err
		}
		object, ok := entry.DirEntry().(*common.BucketContent)
		if !ok {
			return nil, fmt.Errorf("expected an object in recursive bucket listing, got %q", entry.Path())
		}
		key := object.Key
		if !strings.HasPrefix(key, prefix) {
			return nil, fmt.Errorf("bucket listing returned key %q outside destination prefix %q", key, prefix)
		}
		if key <= previousKey {
			return nil, fmt.Errorf("bucket listing is not strictly sorted: %q after %q", key, previousKey)
		}
		previousKey = key

		for nextLocal < len(files) && files[nextLocal].key < key {
			nextLocal++
		}
		if nextLocal == len(files) || files[nextLocal].key != key {
			deletedFiles = append(deletedFiles, key)
			continue
		}
		nextLocal++
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return deletedFiles, nil
}

func getFileStats(ctx context.Context, destination mgcSchemaPkg.URI, cfg common.Config) (fileSyncStats, error) {
	dstHead, err := headObject(ctx, headObjectParams{
		Destination: destination,
	}, cfg)
	if err != nil {
		return fileSyncStats{}, err
	}
	dstModTime, err := time.Parse(time.RFC1123, dstHead.LastModified)
	if err != nil {
		logger().Debug("%s %s\n", dstModTime, err)
		return fileSyncStats{}, err
	}
	return fileSyncStats{
		SourceLength:  dstHead.ContentLength,
		SourceModTime: dstModTime.Unix(),
		Etag:          cleanEtag(dstHead.ETag),
	}, nil
}

func cleanEtag(etag string) string {
	return strings.Trim(etag, "\"")
}

func uploadFile(ctx context.Context, local mgcSchemaPkg.URI, bucket mgcSchemaPkg.URI, cfg common.Config) error {
	_, err := upload(
		ctx,
		uploadParams{Source: mgcSchemaPkg.FilePath(local), Destination: bucket},
		cfg,
	)
	return err
}

func (c *UploadCounter) Increment() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.v++
}

func (c *UploadCounter) Value() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.v
}

func processSyncFiles(ctx context.Context, cfg common.Config, files []syncFile, progressBar *pterm.ProgressbarPrinter) (int, error) {
	results := make(chan error, cfg.Workers)
	filesChan := make(chan syncFile, cfg.Workers)

	var uploaded UploadCounter
	var progressMu sy.Mutex
	var wg sy.WaitGroup
	wg.Add(cfg.Workers)
	for i := 0; i < cfg.Workers; i++ {
		go func() {
			defer wg.Done()
			syncWorker(ctx, cfg, filesChan, results, progressBar, &progressMu, &uploaded)
		}()
	}

	go func() {
		defer close(filesChan)
		for _, file := range files {
			select {
			case filesChan <- file:
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(results)
	}()

	var errs []error
	for err := range results {
		if err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return 0, fmt.Errorf("%d of %d file(s) failed to sync:\n%w", len(errs), len(files), errors.Join(errs...))
	}

	return int(uploaded.Value()), ctx.Err()
}

func syncWorker(ctx context.Context, cfg common.Config, files <-chan syncFile, results chan<- error, progressBar *pterm.ProgressbarPrinter, progressMu *sy.Mutex, uploads *UploadCounter) {
	for {
		select {
		case file, ok := <-files:
			if !ok {
				return
			}
			uploaded, err := processSyncFile(ctx, cfg, file)
			if err != nil {
				select {
				case results <- err:
				case <-ctx.Done():
					return
				}
				continue
			}
			if uploaded {
				uploads.Increment()
			}
			progressMu.Lock()
			progressBar.Increment()
			progressMu.Unlock()
		case <-ctx.Done():
			return
		}
	}
}

func processSyncFile(ctx context.Context, cfg common.Config, file syncFile) (bool, error) {
	if file.err != nil {
		return false, file.err
	}
	info, err := os.Stat(file.source.String())
	if err != nil {
		return false, err
	}

	// LIST may temporarily omit an existing object.
	fileStats, err := getFileStats(ctx, file.destination, cfg)
	if err != nil {
		logger().Debugw("error getting file stats", "error", err)
	}
	isSameSize := info.Size() == fileStats.SourceLength
	isLocalOlderThenBucket := info.ModTime().Unix() < fileStats.SourceModTime
	if err == nil && isSameSize && isLocalOlderThenBucket {
		logger().Debugf("Skipping file [%s] - no change", file.source)
		return false, nil
	}

	err = uploadFile(ctx, file.source, file.destination, cfg)
	if err != nil {
		return false, &common.ObjectError{Url: mgcSchemaPkg.URI(file.source.Path()), Err: err}
	}

	return true, nil
}
