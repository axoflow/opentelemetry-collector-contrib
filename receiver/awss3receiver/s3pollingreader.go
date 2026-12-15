// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package awss3receiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/awss3receiver"

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/extension/xextension/storage"
	"go.uber.org/zap"
)

const (
	pollingMetaKey           = "meta"
	pollingPartitionPrefix   = "partition/"
	pollingFlushInterval     = 10 * time.Second
	pollingStorageClientName = "polling"
)

// objectProgress is how far into one object the pipeline has got. The reader puts it in the
// context of the object callback, and the logs receiver updates it.
type objectProgress struct {
	// skip is the number of leading records still to drop: an earlier read delivered them.
	skip int64
	// accepted is the number of records of the object accounted for, the dropped ones included.
	accepted int64
}

type objectProgressKey struct{}

func objectProgressFrom(ctx context.Context) *objectProgress {
	progress, _ := ctx.Value(objectProgressKey{}).(*objectProgress)
	return progress
}

// objectState is the checkpoint of one object.
type objectState struct {
	// ETag of the object when it was read in full. Empty while a read is unfinished.
	ETag string `json:"e,omitempty"`
	// Records is the number of records delivered. Only log records are counted.
	Records int64 `json:"c,omitempty"`
}

type pollingMeta struct {
	// Start is the time the reader follows the bucket from. Older objects are not read.
	Start time.Time `json:"start"`
	// Cursor is the start of the oldest partition that is still listed.
	Cursor time.Time `json:"cursor"`
}

// s3PollingReader follows a bucket without notifications. On every interval it lists the
// partitions from the cursor to now and reads each object it has not read yet, or whose
// ETag has changed since. A partition stops being listed once it has ended for longer than
// the late arrival window and all of its objects are read.
type s3PollingReader struct {
	// The time based reader supplies the clients and the key layout of a partition.
	*s3TimeBasedReader

	receiverID      component.ID
	interval        time.Duration
	lateWindow      time.Duration
	timeStep        time.Duration
	configuredStart time.Time
	storageID       *component.ID

	client     storage.Client
	meta       pollingMeta
	partitions map[string]map[string]objectState
	dirty      map[string]struct{}
	lastFlush  time.Time
	now        func() time.Time
}

func newS3PollingReader(ctx context.Context, logger *zap.Logger, cfg *Config, receiverID component.ID) (*s3PollingReader, error) {
	listObjectsClient, singleObjectClient, err := newS3Client(ctx, cfg.S3Downloader)
	if err != nil {
		return nil, err
	}
	var configuredStart time.Time
	if cfg.StartTime != "" {
		configuredStart, err = parseTime(cfg.StartTime, "starttime")
		if err != nil {
			return nil, err
		}
	}
	location := time.Local
	if cfg.S3Downloader.S3PartitionTimezone != "" {
		location, err = time.LoadLocation(cfg.S3Downloader.S3PartitionTimezone)
		if err != nil {
			return nil, fmt.Errorf("invalid S3 partition timezone: %w", err)
		}
	}
	timeStep, err := determineTimestep(cfg.S3Downloader.S3PartitionFormat)
	if err != nil {
		return nil, err
	}
	interval := cfg.Polling.Interval
	if interval == 0 {
		interval = defaultPollingInterval
	}
	lateWindow := cfg.Polling.LateArrivalWindow
	if lateWindow == 0 {
		lateWindow = defaultPollingLateArrivalWindow
	}
	return &s3PollingReader{
		s3TimeBasedReader: &s3TimeBasedReader{
			logger:                         logger,
			listObjectsClient:              listObjectsClient,
			singleObjectClient:             singleObjectClient,
			s3Bucket:                       cfg.S3Downloader.S3Bucket,
			s3Prefix:                       cfg.S3Downloader.S3Prefix,
			filePrefix:                     cfg.S3Downloader.FilePrefix,
			filePrefixIncludeTelemetryType: cfg.S3Downloader.FilePrefixIncludeTelemetryType,
			s3PartitionFormat:              cfg.S3Downloader.S3PartitionFormat,
			S3PartitionTimeLocation:        location,
		},
		receiverID:      receiverID,
		interval:        interval,
		lateWindow:      lateWindow,
		timeStep:        timeStep,
		configuredStart: configuredStart,
		storageID:       cfg.Polling.StorageID,
		client:          storage.NewNopClient(),
		partitions:      map[string]map[string]objectState{},
		dirty:           map[string]struct{}{},
		now:             time.Now,
	}, nil
}

// start opens the checkpoint storage and loads the checkpoint, or begins a new one.
func (r *s3PollingReader) start(ctx context.Context, host component.Host, telemetryType string) error {
	if r.storageID != nil {
		extension, ok := host.GetExtensions()[*r.storageID]
		if !ok {
			return fmt.Errorf("storage extension %q not found", r.storageID)
		}
		storageExtension, ok := extension.(storage.Extension)
		if !ok {
			return fmt.Errorf("extension %q is not a storage extension", r.storageID)
		}
		client, err := storageExtension.GetClient(ctx, component.KindReceiver, r.receiverID, pollingStorageClientName+"_"+telemetryType)
		if err != nil {
			return err
		}
		r.client = client
	}

	stored, err := r.client.Get(ctx, pollingMetaKey)
	if err != nil {
		return err
	}
	if stored != nil {
		if err = json.Unmarshal(stored, &r.meta); err != nil {
			return fmt.Errorf("invalid polling checkpoint: %w", err)
		}
	}
	switch {
	case r.meta.Start.IsZero():
		// First start: follow the bucket from the configured time, or from now.
		r.meta.Start = r.configuredStart
		if r.meta.Start.IsZero() {
			r.meta.Start = r.now()
		}
		r.meta.Cursor = r.partitionStart(r.meta.Start)
	case !r.configuredStart.IsZero() && !r.configuredStart.Equal(r.meta.Start):
		// The start time was changed: list again from there. Objects of the partitions
		// that are still in the checkpoint are not read twice.
		r.meta.Start = r.configuredStart
		r.meta.Cursor = r.partitionStart(r.meta.Start)
	}
	r.logger.Info("Polling for telemetry", zap.Time("start_time", r.meta.Start), zap.Time("cursor", r.meta.Cursor), zap.Duration("interval", r.interval))
	return nil
}

func (r *s3PollingReader) readAll(ctx context.Context, telemetryType string, dataCallback s3ObjectCallback) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		r.pollOnce(ctx, telemetryType, dataCallback)
		select {
		case <-ctx.Done():
			// The context is cancelled, the checkpoint still has to be written.
			closeCtx := context.WithoutCancel(ctx)
			r.flush(closeCtx)
			if err := r.client.Close(closeCtx); err != nil {
				r.logger.Warn("Failed to close the polling checkpoint storage", zap.Error(err))
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// pollOnce lists every partition from the cursor to now, and moves the cursor past the
// leading partitions that are finished.
func (r *s3PollingReader) pollOnce(ctx context.Context, telemetryType string, dataCallback s3ObjectCallback) {
	now := r.now()
	canAdvance := true
	lastKey := ""
	scan := func(t time.Time) bool {
		key := getTimeKey(r.s3PartitionFormat, t, r.S3PartitionTimeLocation)
		if key == lastKey {
			return true
		}
		lastKey = key
		finished, err := r.scanPartition(ctx, t, key, telemetryType, dataCallback)
		if err != nil {
			if ctx.Err() == nil {
				r.logger.Error("Failed to list telemetry, retrying on the next poll", zap.String("partition", key), zap.Error(err))
			}
			return false
		}
		next := r.nextPartition(t)
		if canAdvance && finished && !now.Before(next.Add(r.lateWindow)) {
			r.meta.Cursor = next
			delete(r.partitions, key)
			delete(r.dirty, key)
			if err := r.client.Delete(ctx, pollingPartitionPrefix+key); err != nil {
				r.logger.Warn("Failed to remove a finished partition from the polling checkpoint", zap.String("partition", key), zap.Error(err))
			}
		} else {
			canAdvance = false
		}
		return true
	}

	ok := true
	for t := r.meta.Cursor; ok && !t.After(now); t = r.nextPartition(t) {
		ok = scan(t)
	}
	if ok {
		// The steps above are aligned to the cursor, so they can stop short of the
		// partition that now is in.
		scan(now)
	}
	r.flush(context.WithoutCancel(ctx))
}

// scanPartition reads the objects of one partition that are new or changed. It reports
// whether every object of the partition is read in full.
func (r *s3PollingReader) scanPartition(ctx context.Context, t time.Time, partitionKey, telemetryType string, dataCallback s3ObjectCallback) (bool, error) {
	states, err := r.partition(ctx, partitionKey)
	if err != nil {
		return false, err
	}
	prefix := r.getObjectPrefixForTime(t, telemetryType)
	r.logger.Debug("Finding telemetry with prefix", zap.String("prefix", prefix))
	pager := r.listObjectsClient.NewListObjectsV2Paginator(&s3.ListObjectsV2Input{Bucket: &r.s3Bucket, Prefix: &prefix})

	finished := true
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return false, err
		}
		for _, obj := range page.Contents {
			key := aws.ToString(obj.Key)
			if strings.HasSuffix(key, "/") {
				continue
			}
			if obj.LastModified != nil && obj.LastModified.Before(r.meta.Start) {
				continue
			}
			state := states[key]
			etag := aws.ToString(obj.ETag)
			if state.ETag != "" && state.ETag == etag {
				continue
			}

			// A changed object is expected to have grown: the records that are already
			// delivered are dropped from the new read.
			progress := &objectProgress{skip: state.Records}
			err = r.readObject(context.WithValue(ctx, objectProgressKey{}, progress), key, dataCallback)
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if err != nil {
				r.logger.Error("Failed to read telemetry, retrying on the next poll", zap.String("key", key), zap.Error(err))
				finished = false
				state.ETag = ""
				state.Records = max(state.Records, progress.accepted)
			} else {
				r.logger.Debug("Retrieved telemetry", zap.String("key", key))
				state = objectState{ETag: etag, Records: progress.accepted}
			}
			states[key] = state
			r.dirty[partitionKey] = struct{}{}
			if r.now().Sub(r.lastFlush) >= pollingFlushInterval {
				r.flush(ctx)
			}
		}
	}
	return finished, nil
}

func (r *s3PollingReader) readObject(ctx context.Context, key string, dataCallback s3ObjectCallback) error {
	body, err := retrieveS3Object(ctx, r.singleObjectClient, r.s3Bucket, key)
	if err != nil {
		return err
	}
	return processS3Object(ctx, key, body, dataCallback)
}

// partition returns the checkpoint of a partition, loading it from the storage on first use.
func (r *s3PollingReader) partition(ctx context.Context, partitionKey string) (map[string]objectState, error) {
	if states, ok := r.partitions[partitionKey]; ok {
		return states, nil
	}
	states := map[string]objectState{}
	stored, err := r.client.Get(ctx, pollingPartitionPrefix+partitionKey)
	if err != nil {
		return nil, err
	}
	if stored != nil {
		if err = json.Unmarshal(stored, &states); err != nil {
			return nil, fmt.Errorf("invalid polling checkpoint of partition %q: %w", partitionKey, err)
		}
	}
	r.partitions[partitionKey] = states
	return states, nil
}

// flush writes the changed part of the checkpoint. A failure is logged and the write is
// tried again on the next flush: the worst case is reading some objects twice after a restart.
func (r *s3PollingReader) flush(ctx context.Context) {
	r.lastFlush = r.now()
	for partitionKey := range r.dirty {
		encoded, err := json.Marshal(r.partitions[partitionKey])
		if err == nil {
			err = r.client.Set(ctx, pollingPartitionPrefix+partitionKey, encoded)
		}
		if err != nil {
			r.logger.Warn("Failed to write the polling checkpoint", zap.String("partition", partitionKey), zap.Error(err))
			continue
		}
		delete(r.dirty, partitionKey)
	}
	encoded, err := json.Marshal(r.meta)
	if err == nil {
		err = r.client.Set(ctx, pollingMetaKey, encoded)
	}
	if err != nil {
		r.logger.Warn("Failed to write the polling checkpoint", zap.Error(err))
	}
}

func (r *s3PollingReader) partitionStart(t time.Time) time.Time {
	if r.timeStep == 24*time.Hour {
		local := t.In(r.S3PartitionTimeLocation)
		return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, r.S3PartitionTimeLocation)
	}
	return t.Truncate(r.timeStep)
}

func (r *s3PollingReader) nextPartition(t time.Time) time.Time {
	if r.timeStep == 24*time.Hour {
		// Not 24 hours: a day with a daylight saving change is shorter or longer.
		return t.In(r.S3PartitionTimeLocation).AddDate(0, 0, 1)
	}
	return t.Add(r.timeStep)
}
