// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package awss3receiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/awss3receiver"

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/extension/xextension/storage"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver/receiverhelper"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.uber.org/zap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/awss3receiver/internal/metadata"
)

// memoryStorage is a storage extension with one client that keeps the values in a map.
type memoryStorage struct {
	storage.Client
	values map[string][]byte
}

func newMemoryStorage() *memoryStorage {
	return &memoryStorage{Client: storage.NewNopClient(), values: map[string][]byte{}}
}

func (*memoryStorage) Start(context.Context, component.Host) error { return nil }
func (*memoryStorage) Shutdown(context.Context) error              { return nil }

func (m *memoryStorage) GetClient(context.Context, component.Kind, component.ID, string) (storage.Client, error) {
	return m, nil
}

func (m *memoryStorage) Get(_ context.Context, key string) ([]byte, error) {
	return m.values[key], nil
}

func (m *memoryStorage) Set(_ context.Context, key string, value []byte) error {
	m.values[key] = value
	return nil
}

func (m *memoryStorage) Delete(_ context.Context, key string) error {
	delete(m.values, key)
	return nil
}

type storageHost struct {
	component.Host
	extensions map[component.ID]component.Component
}

func (h storageHost) GetExtensions() map[component.ID]component.Component {
	return h.extensions
}

// pollingBucket is a bucket with day folders under org/dnslogs, as the reader lists it.
type pollingBucket struct {
	objects  []types.Object
	prefixes []string
}

func (b *pollingBucket) put(key, etag string, modified time.Time) {
	for i := range b.objects {
		if *b.objects[i].Key == key {
			b.objects[i].ETag = aws.String(etag)
			b.objects[i].LastModified = aws.Time(modified)
			return
		}
	}
	b.objects = append(b.objects, types.Object{Key: aws.String(key), ETag: aws.String(etag), LastModified: aws.Time(modified)})
}

func (b *pollingBucket) list(params *s3.ListObjectsV2Input) ListObjectsV2Pager {
	b.prefixes = append(b.prefixes, *params.Prefix)
	page := &s3.ListObjectsV2Output{}
	for _, obj := range b.objects {
		if len(*obj.Key) >= len(*params.Prefix) && (*obj.Key)[:len(*params.Prefix)] == *params.Prefix {
			page.Contents = append(page.Contents, obj)
		}
	}
	return &mockListObjectsV2Pager{Pages: []*s3.ListObjectsV2Output{page}}
}

func newTestPollingReader(t *testing.T, bucket *pollingBucket, store *memoryStorage, configuredStart time.Time, now *time.Time) *s3PollingReader {
	t.Helper()
	storageID := component.MustNewID("file_storage")
	reader := &s3PollingReader{
		s3TimeBasedReader: &s3TimeBasedReader{
			logger:            zap.NewNop(),
			listObjectsClient: mockListObjectsAPI(bucket.list),
			singleObjectClient: &mockSingleObjectAPI{
				getObjectFunc: func(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
					return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(nil))}, nil
				},
			},
			s3Bucket:                "bucket",
			s3Prefix:                "org/dnslogs",
			s3PartitionFormat:       "%Y-%m-%d",
			S3PartitionTimeLocation: time.UTC,
		},
		receiverID:      component.MustNewID("aws_s3"),
		interval:        time.Minute,
		lateWindow:      2 * time.Hour,
		timeStep:        24 * time.Hour,
		configuredStart: configuredStart,
		storageID:       &storageID,
		client:          storage.NewNopClient(),
		partitions:      map[string]map[string]objectState{},
		dirty:           map[string]struct{}{},
		now:             func() time.Time { return *now },
	}
	host := storageHost{Host: componenttest.NewNopHost(), extensions: map[component.ID]component.Component{storageID: store}}
	require.NoError(t, reader.start(t.Context(), host, "logs"))
	return reader
}

// readKeys returns a callback that records the keys it is called with, and the number of
// records the reader asks it to skip.
func readKeys(keys *[]string, skips map[string]int64) s3ObjectCallback {
	return func(ctx context.Context, key string, _ io.Reader) error {
		*keys = append(*keys, key)
		if skips != nil {
			skips[key] = objectProgressFrom(ctx).skip
		}
		return nil
	}
}

func TestPolling_readsEachObjectOnce(t *testing.T) {
	now := time.Date(2021, 2, 1, 10, 5, 0, 0, time.UTC)
	start := time.Date(2021, 2, 1, 10, 0, 0, 0, time.UTC)
	bucket := &pollingBucket{}
	bucket.put("org/dnslogs/2021-02-01/", "dir", start.Add(time.Minute))
	bucket.put("org/dnslogs/2021-02-01/old.csv.gz", "e0", start.Add(-time.Hour))
	bucket.put("org/dnslogs/2021-02-01/a.csv.gz", "e1", start.Add(time.Minute))
	bucket.put("org/proxylogs/2021-02-01/p.csv.gz", "e2", start.Add(time.Minute))
	reader := newTestPollingReader(t, bucket, newMemoryStorage(), start, &now)

	var keys []string
	reader.pollOnce(t.Context(), "logs", readKeys(&keys, nil))
	require.Equal(t, []string{"org/dnslogs/2021-02-01/a.csv.gz"}, keys, "only the new object under the prefix, written after the start time")
	require.Equal(t, []string{"org/dnslogs/2021-02-01/"}, bucket.prefixes)

	bucket.put("org/dnslogs/2021-02-01/b.csv.gz", "e3", now)
	keys = nil
	reader.pollOnce(t.Context(), "logs", readKeys(&keys, nil))
	require.Equal(t, []string{"org/dnslogs/2021-02-01/b.csv.gz"}, keys)
}

func TestPolling_changedObjectIsReadFromWhereItStopped(t *testing.T) {
	now := time.Date(2021, 2, 1, 10, 5, 0, 0, time.UTC)
	bucket := &pollingBucket{}
	bucket.put("org/dnslogs/2021-02-01/a.csv.gz", "e1", now)
	reader := newTestPollingReader(t, bucket, newMemoryStorage(), now.Add(-time.Hour), &now)

	reader.pollOnce(t.Context(), "logs", func(ctx context.Context, _ string, _ io.Reader) error {
		objectProgressFrom(ctx).accepted = 10
		return nil
	})

	bucket.put("org/dnslogs/2021-02-01/a.csv.gz", "e2", now)
	var keys []string
	skips := map[string]int64{}
	reader.pollOnce(t.Context(), "logs", readKeys(&keys, skips))
	require.Equal(t, map[string]int64{"org/dnslogs/2021-02-01/a.csv.gz": 10}, skips)
}

func TestPolling_failedObjectIsRetried(t *testing.T) {
	now := time.Date(2021, 2, 1, 10, 5, 0, 0, time.UTC)
	bucket := &pollingBucket{}
	bucket.put("org/dnslogs/2021-02-01/a.csv.gz", "e1", now)
	bucket.put("org/dnslogs/2021-02-01/b.csv.gz", "e2", now)
	reader := newTestPollingReader(t, bucket, newMemoryStorage(), now.Add(-time.Hour), &now)

	var keys []string
	reader.pollOnce(t.Context(), "logs", func(ctx context.Context, key string, _ io.Reader) error {
		keys = append(keys, key)
		if key == "org/dnslogs/2021-02-01/a.csv.gz" {
			objectProgressFrom(ctx).accepted = 3
			return errors.New("pipeline is full")
		}
		return nil
	})
	require.Len(t, keys, 2, "a failed object does not hold back the next one")

	keys = nil
	skips := map[string]int64{}
	reader.pollOnce(t.Context(), "logs", readKeys(&keys, skips))
	require.Equal(t, map[string]int64{"org/dnslogs/2021-02-01/a.csv.gz": 3}, skips)
}

func TestPolling_partitionIsListedUntilLateArrivalWindowEnds(t *testing.T) {
	start := time.Date(2021, 2, 1, 17, 32, 0, 0, time.UTC)
	now := time.Date(2021, 2, 2, 1, 0, 0, 0, time.UTC)
	bucket := &pollingBucket{}
	store := newMemoryStorage()
	reader := newTestPollingReader(t, bucket, store, start, &now)
	noop := func(context.Context, string, io.Reader) error { return nil }

	reader.pollOnce(t.Context(), "logs", noop)
	require.Equal(t, []string{"org/dnslogs/2021-02-01/", "org/dnslogs/2021-02-02/"}, bucket.prefixes, "one hour after midnight")

	now = time.Date(2021, 2, 2, 2, 0, 0, 0, time.UTC)
	bucket.prefixes = nil
	reader.pollOnce(t.Context(), "logs", noop)
	require.Equal(t, []string{"org/dnslogs/2021-02-01/", "org/dnslogs/2021-02-02/"}, bucket.prefixes, "the poll that ends the window still lists")

	bucket.prefixes = nil
	reader.pollOnce(t.Context(), "logs", noop)
	require.Equal(t, []string{"org/dnslogs/2021-02-02/"}, bucket.prefixes)
}

func TestPolling_partitionWithFailedObjectStaysListed(t *testing.T) {
	start := time.Date(2021, 2, 1, 17, 32, 0, 0, time.UTC)
	now := time.Date(2021, 2, 3, 12, 0, 0, 0, time.UTC)
	bucket := &pollingBucket{}
	bucket.put("org/dnslogs/2021-02-01/a.csv.gz", "e1", start.Add(time.Minute))
	reader := newTestPollingReader(t, bucket, newMemoryStorage(), start, &now)
	failing := func(context.Context, string, io.Reader) error { return errors.New("pipeline is full") }

	reader.pollOnce(t.Context(), "logs", failing)
	bucket.prefixes = nil
	reader.pollOnce(t.Context(), "logs", failing)
	require.Equal(t, []string{"org/dnslogs/2021-02-01/", "org/dnslogs/2021-02-02/", "org/dnslogs/2021-02-03/"}, bucket.prefixes)
}

func TestPolling_checkpointSurvivesRestart(t *testing.T) {
	now := time.Date(2021, 2, 1, 10, 5, 0, 0, time.UTC)
	bucket := &pollingBucket{}
	bucket.put("org/dnslogs/2021-02-01/a.csv.gz", "e1", now.Add(time.Minute))
	store := newMemoryStorage()

	// No start time is configured: the reader follows the bucket from its first start.
	reader := newTestPollingReader(t, bucket, store, time.Time{}, &now)
	var keys []string
	reader.pollOnce(t.Context(), "logs", readKeys(&keys, nil))
	require.Len(t, keys, 1)

	bucket.put("org/dnslogs/2021-02-01/b.csv.gz", "e2", now.Add(2*time.Minute))
	now = now.Add(time.Hour)
	restarted := newTestPollingReader(t, bucket, store, time.Time{}, &now)
	keys = nil
	restarted.pollOnce(t.Context(), "logs", readKeys(&keys, nil))
	require.Equal(t, []string{"org/dnslogs/2021-02-01/b.csv.gz"}, keys, "written while the receiver was down, and not older than its first start")
}

func TestPolling_missingStorageExtension(t *testing.T) {
	storageID := component.MustNewID("file_storage")
	reader := &s3PollingReader{s3TimeBasedReader: &s3TimeBasedReader{logger: zap.NewNop()}, storageID: &storageID}
	require.ErrorContains(t, reader.start(t.Context(), componenttest.NewNopHost(), "logs"), `storage extension "file_storage" not found`)
}

func TestLogsReceiver_consumeDropsDeliveredRecords(t *testing.T) {
	obsrecv, err := receiverhelper.NewObsReport(receiverhelper.ObsReportSettings{ReceiverCreateSettings: receivertest.NewNopSettings(metadata.Type)})
	require.NoError(t, err)
	rcvr := &awss3Receiver{obsrecv: obsrecv}
	sink := &consumertest.LogsSink{}
	logsRcvr := &logsReceiver{consumer: sink}

	batch := func(bodies ...string) plog.Logs {
		logs := plog.NewLogs()
		records := logs.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty().LogRecords()
		for _, body := range bodies {
			records.AppendEmpty().Body().SetStr(body)
		}
		return logs
	}

	progress := &objectProgress{skip: 3}
	ctx := context.WithValue(t.Context(), objectProgressKey{}, progress)
	require.NoError(t, logsRcvr.consume(ctx, rcvr, "csv", batch("1", "2")))
	require.NoError(t, logsRcvr.consume(ctx, rcvr, "csv", batch("3", "4", "5")))
	require.NoError(t, logsRcvr.consume(ctx, rcvr, "csv", batch("6")))

	var bodies []string
	for _, logs := range sink.AllLogs() {
		records := logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords()
		for i := 0; i < records.Len(); i++ {
			bodies = append(bodies, records.At(i).Body().Str())
		}
	}
	require.Equal(t, []string{"4", "5", "6"}, bodies)
	require.Equal(t, int64(6), progress.accepted)
}
