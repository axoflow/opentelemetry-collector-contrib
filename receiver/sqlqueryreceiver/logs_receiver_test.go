// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package sqlqueryreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/sqlqueryreceiver"

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.opentelemetry.io/collector/scraper/scraperhelper"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage/storagetest"
	"github.com/open-telemetry/opentelemetry-collector-contrib/internal/sqlquery"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/sqlqueryreceiver/internal/metadata"
)

func TestLogsQueryReceiver_Collect(t *testing.T) {
	now := time.Now()

	fakeClient := &sqlquery.FakeDBClient{
		StringMaps: [][]sqlquery.StringMap{
			{{"col1": "42"}, {"col1": "63"}},
		},
	}
	queryReceiver := logsQueryReceiver{
		client: fakeClient,
		query: sqlquery.Query{
			Logs: []sqlquery.LogsCfg{
				{
					BodyColumn: "col1",
				},
			},
		},
	}
	logs, err := queryReceiver.collect(t.Context())
	assert.NoError(t, err)
	assert.NotNil(t, logs)
	assert.Equal(t, 2, logs.LogRecordCount())

	logRecord := logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0)
	assert.Equal(t, "42", logRecord.Body().Str())
	assert.GreaterOrEqual(t, logRecord.ObservedTimestamp(), pcommon.NewTimestampFromTime(now))

	logRecord = logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(1)
	assert.Equal(t, "63", logRecord.Body().Str())
	assert.GreaterOrEqual(t, logRecord.ObservedTimestamp(), pcommon.NewTimestampFromTime(now))

	assert.Equal(t,
		logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).ObservedTimestamp(),
		logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(1).ObservedTimestamp(),
		"Observed timestamps of all log records collected in a single scrape should be equal",
	)
}

func TestLogsQueryReceiver_MissingColumnInResultSet(t *testing.T) {
	fakeClient := &sqlquery.FakeDBClient{
		StringMaps: [][]sqlquery.StringMap{
			{{"col1": "42"}},
		},
	}
	queryReceiver := logsQueryReceiver{
		client: fakeClient,
		query: sqlquery.Query{
			Logs: []sqlquery.LogsCfg{
				{
					BodyColumn:       "expected_body_column",
					AttributeColumns: []string{"expected_column", "expected_column_2"},
				},
			},
		},
	}
	_, err := queryReceiver.collect(t.Context())
	assert.ErrorContains(t, err, "rowToLog: attribute_column 'expected_column' not found in result set")
	assert.ErrorContains(t, err, "rowToLog: attribute_column 'expected_column_2' not found in result set")
	assert.ErrorContains(t, err, "rowToLog: body_column 'expected_body_column' not found in result set")
}

func TestLogsQueryReceiver_BothDatasourceFields(t *testing.T) {
	createReceiver := createLogsReceiverFunc(fakeDBConnect, mkFakeClient)
	ctx := t.Context()
	receiver, err := createReceiver(
		ctx,
		receivertest.NewNopSettings(metadata.Type),
		&Config{
			Config: sqlquery.Config{
				ControllerConfig: scraperhelper.ControllerConfig{
					CollectionInterval: 10 * time.Second,
					InitialDelay:       time.Second,
				},
				Driver:     "mysql",
				DataSource: "my-datasource", // This should be used
				Host:       "localhost",
				Port:       3306,
				Database:   "ignored-database",
				Username:   "ignored-user",
				Password:   "ignored-pass",

				Queries: []sqlquery.Query{{
					SQL: "select * from foo",
					Logs: []sqlquery.LogsCfg{
						{
							BodyColumn: "col1",
						},
					},
				}},
			},
		},
		consumertest.NewNop(),
	)
	require.NoError(t, err)
	err = receiver.Start(ctx, componenttest.NewNopHost())
	require.NoError(t, err)
	require.NoError(t, receiver.Shutdown(ctx))
}

func TestLogsQueryReceiver_UnreferencedNullColumnWarning(t *testing.T) {
	// An unreferenced NULL column should only produce a warning when
	// IgnoreNullValues is false (or unset). When true, no warning is logged.
	// In all cases the log record itself is collected successfully.
	tests := []struct {
		name             string
		ignoreNullValues bool
		expectWarning    bool
	}{
		{name: "default", ignoreNullValues: false, expectWarning: true},
		{name: "explicit_false", ignoreNullValues: false, expectWarning: true},
		{name: "true", ignoreNullValues: true, expectWarning: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			col1 := "col1"
			col1Value := "42"
			fakeClient := &sqlquery.FakeDBClient{
				StringMaps: [][]sqlquery.StringMap{
					{{col1: col1Value}},
				},
				// fakeClient.QueryRows will return ErrNullValueWarning on top of the StringMaps
				ErrNullValueWarning: true,
			}

			core, recorded := observer.New(zap.WarnLevel)
			logger := zap.New(core)

			queryReceiver := logsQueryReceiver{
				client: fakeClient,
				query: sqlquery.Query{
					IgnoreNullValues: tt.ignoreNullValues,
					Logs: []sqlquery.LogsCfg{
						{
							BodyColumn:       col1,
							AttributeColumns: []string{col1},
						},
					},
				},
				logger: logger,
			}
			logs, err := queryReceiver.collect(t.Context())
			assert.NoError(t, err)
			assert.Equal(t, 1, logs.LogRecordCount())
			assert.Equal(t, col1Value, logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).Body().Str())

			if tt.expectWarning {
				all := recorded.All()
				require.Len(t, all, 1)
				assert.Equal(t, "problems encountered getting log rows", all[0].Message)
				assert.Equal(t, sqlquery.ErrNullValueWarning.Error(), all[0].ContextMap()["error"])
			} else {
				assert.Empty(t, recorded.All(), "expected no warnings when IgnoreNullValues is true")
			}
		})
	}
}

func TestLogsQueryReceiver_NullValue_ReferencedNullColumnStillErrors(t *testing.T) {
	// An error must be returned when a referenced column (BodyColumn) is NULL,
	// regardless of the IgnoreNullValues setting.
	tests := []struct {
		name             string
		ignoreNullValues bool
	}{
		{name: "default", ignoreNullValues: false},
		{name: "explicit_false", ignoreNullValues: false},
		{name: "true", ignoreNullValues: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &sqlquery.FakeDBClient{
				StringMaps: [][]sqlquery.StringMap{
					{{"other_col": "val"}}, // BodyColumn "missing_col" is absent
				},
				ErrNullValueWarning: true,
			}

			queryReceiver := logsQueryReceiver{
				client: fakeClient,
				query: sqlquery.Query{
					IgnoreNullValues: tt.ignoreNullValues,
					Logs: []sqlquery.LogsCfg{
						{
							BodyColumn: "missing_col",
						},
					},
				},
				logger: zap.NewNop(),
			}
			_, err := queryReceiver.collect(t.Context())
			require.Error(t, err)
			assert.ErrorContains(t, err, "body_column 'missing_col' not found in result set")
		})
	}
}

func TestLogsReceiver_InitialDelay(t *testing.T) {
	fakeClient := &sqlquery.FakeDBClient{
		StringMaps: [][]sqlquery.StringMap{
			{{"col1": "42"}},
			{{"col1": "63"}},
		},
	}

	createReceiver := createLogsReceiverFunc(fakeDBConnect, func(sqlquery.Db, string, *zap.Logger, sqlquery.TelemetryConfig) sqlquery.DbClient {
		return fakeClient
	})

	ctx := t.Context()
	initialDelay := 50 * time.Millisecond
	collectionInterval := 100 * time.Millisecond

	receiver, err := createReceiver(
		ctx,
		receivertest.NewNopSettings(metadata.Type),
		&Config{
			Config: sqlquery.Config{
				ControllerConfig: scraperhelper.ControllerConfig{
					CollectionInterval: collectionInterval,
					InitialDelay:       initialDelay,
				},
				Driver:     "postgres",
				DataSource: "my-datasource",
				Queries: []sqlquery.Query{{
					SQL: "select * from foo",
					Logs: []sqlquery.LogsCfg{{
						BodyColumn: "col1",
					}},
				}},
			},
		},
		&consumertest.LogsSink{},
	)
	require.NoError(t, err)

	require.NoError(t, receiver.Start(ctx, componenttest.NewNopHost()))
	defer func() {
		_ = receiver.Shutdown(ctx)
	}()

	time.Sleep(initialDelay / 2)
	sink := receiver.(*logsReceiver).nextConsumer.(*consumertest.LogsSink)
	assert.Equal(t, 0, sink.LogRecordCount(), "should not collect before initial delay")

	require.Eventually(t, func() bool {
		return sink.LogRecordCount() >= 1
	}, initialDelay+50*time.Millisecond, 5*time.Millisecond)
}

func TestStatusReportingLogs(t *testing.T) {
	fakeClient := &sqlquery.FakeDBClient{
		StringMaps: [][]sqlquery.StringMap{
			{{"col1": "42"}},
		},
	}
	createReceiver := createLogsReceiverFunc(fakeDBConnect, func(sqlquery.Db, string, *zap.Logger, sqlquery.TelemetryConfig) sqlquery.DbClient {
		return fakeClient
	})

	ctx := t.Context()
	statusEvents := make(chan *componentstatus.Event, 10)
	host := &statusReporterHost{
		Host: componenttest.NewNopHost(),
		report: func(event *componentstatus.Event) {
			statusEvents <- event
		},
	}

	receiver, err := createReceiver(
		ctx,
		receivertest.NewNopSettings(metadata.Type),
		&Config{
			Config: sqlquery.Config{
				ControllerConfig: scraperhelper.ControllerConfig{
					CollectionInterval: 10 * time.Millisecond,
				},
				Driver:     "postgres",
				DataSource: "my-datasource",
				Queries: []sqlquery.Query{{
					SQL: "select * from foo",
					Logs: []sqlquery.LogsCfg{{
						BodyColumn: "col1",
					}},
				}},
			},
		},
		consumertest.NewNop(),
	)
	require.NoError(t, err)
	require.NoError(t, receiver.Start(ctx, host))

	select {
	case event := <-statusEvents:
		require.Equal(t, componentstatus.StatusOK, event.Status())
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for status event")
	}

	require.NoError(t, receiver.Shutdown(ctx))
}

type trackingDBClient struct {
	sqlquery.DbClient
	rows           []map[string]any
	trackingValues []any
}

func (c *trackingDBClient) QueryValueRows(_ context.Context, args ...any) ([]pcommon.Map, error) {
	c.trackingValues = append(c.trackingValues, args...)
	rows := make([]pcommon.Map, len(c.rows))
	var errs error
	for i, row := range c.rows {
		rows[i] = pcommon.NewMap()
		errs = errors.Join(errs, rows[i].FromRaw(row))
	}
	return rows, errs
}

func TestLogsReceiver_TrackingValueStoredAfterConsume(t *testing.T) {
	client := &trackingDBClient{rows: []map[string]any{{"id": int64(1)}, {"id": int64(2)}}}
	createReceiver := createLogsReceiverFunc(fakeDBConnect, func(sqlquery.Db, string, *zap.Logger, sqlquery.TelemetryConfig) sqlquery.DbClient {
		return client
	})

	consumeErr := errors.New("refused")
	nextConsumer, err := consumer.NewLogs(func(context.Context, plog.Logs) error {
		return consumeErr
	})
	require.NoError(t, err)

	ctx := t.Context()
	storageID := storagetest.NewStorageID("test")
	receiver, err := createReceiver(
		ctx,
		receivertest.NewNopSettings(metadata.Type),
		&Config{
			Config: sqlquery.Config{
				ControllerConfig: scraperhelper.ControllerConfig{
					CollectionInterval: time.Hour,
				},
				Driver:     "postgres",
				DataSource: "my-datasource",
				StorageID:  &storageID,
				Queries: []sqlquery.Query{{
					SQL:                "select * from foo where id > $1",
					TrackingColumn:     "id",
					TrackingStartValue: "0",
					Logs: []sqlquery.LogsCfg{{
						BodyColumn: "id",
					}},
				}},
			},
		},
		nextConsumer,
	)
	require.NoError(t, err)
	require.NoError(t, receiver.Start(ctx, storagetest.NewStorageHost().WithInMemoryStorageExtension("test")))
	defer func() {
		require.NoError(t, receiver.Shutdown(ctx))
	}()

	rcv := receiver.(*logsReceiver)
	storedTrackingValue := func() string {
		value, getErr := rcv.storageClient.Get(ctx, rcv.queryReceivers[0].trackingValueStorageKey)
		require.NoError(t, getErr)
		return string(value)
	}

	rcv.collect()
	assert.Empty(t, storedTrackingValue())

	consumeErr = nil
	rcv.collect()
	assert.Equal(t, "2", storedTrackingValue())

	rcv.collect()
	assert.Equal(t, []any{"0", "0", "2"}, client.trackingValues)
}

// blockingDBClient blocks in QueryValueRows until the provided context is done,
// then returns the context error. It is used to verify that the configured
// timeout cancels a long-running query.
type blockingDBClient struct{ sqlquery.DbClient }

func (blockingDBClient) QueryValueRows(ctx context.Context, _ ...any) ([]pcommon.Map, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestLogsReceiver_Timeout(t *testing.T) {
	createReceiver := createLogsReceiverFunc(fakeDBConnect, func(sqlquery.Db, string, *zap.Logger, sqlquery.TelemetryConfig) sqlquery.DbClient {
		return blockingDBClient{}
	})

	ctx := t.Context()
	statusEvents := make(chan *componentstatus.Event, 10)
	host := &statusReporterHost{
		Host: componenttest.NewNopHost(),
		report: func(event *componentstatus.Event) {
			statusEvents <- event
		},
	}

	receiver, err := createReceiver(
		ctx,
		receivertest.NewNopSettings(metadata.Type),
		&Config{
			Config: sqlquery.Config{
				ControllerConfig: scraperhelper.ControllerConfig{
					CollectionInterval: 10 * time.Millisecond,
					Timeout:            20 * time.Millisecond,
				},
				Driver:     "postgres",
				DataSource: "my-datasource",
				Queries: []sqlquery.Query{{
					SQL: "select * from foo",
					Logs: []sqlquery.LogsCfg{{
						BodyColumn: "col1",
					}},
				}},
			},
		},
		consumertest.NewNop(),
	)
	require.NoError(t, err)
	require.NoError(t, receiver.Start(ctx, host))
	defer func() {
		require.NoError(t, receiver.Shutdown(ctx))
	}()

	// The blocking query never returns on its own, so the only way a status
	// event with an error is produced is if the configured timeout cancels it.
	require.Eventually(t, func() bool {
		select {
		case event := <-statusEvents:
			return event.Status() == componentstatus.StatusRecoverableError &&
				assert.ErrorIs(t, event.Err(), context.DeadlineExceeded)
		default:
			return false
		}
	}, time.Second, 5*time.Millisecond, "expected a recoverable error status caused by the query timeout")
}

func TestLogsQueryReceiver_TrackingStorageKey(t *testing.T) {
	ctx := t.Context()
	storageClient := storagetest.NewInMemoryClient(component.KindReceiver, component.NewID(metadata.Type), "")
	queryReceiver := newLogsQueryReceiver(
		"query-0: select * from foo where id > $1",
		sqlquery.Query{
			TrackingColumn:     "id",
			TrackingStorageKey: "position",
			Logs:               []sqlquery.LogsCfg{{BodyColumn: "id"}},
		},
		nil,
		nil,
		zap.NewNop(),
		sqlquery.TelemetryConfig{},
		storageClient,
	)
	queryReceiver.client = &sqlquery.FakeDBClient{StringMaps: [][]sqlquery.StringMap{{{"id": "7"}}}}

	_, err := queryReceiver.collect(ctx)
	require.NoError(t, err)
	require.NoError(t, queryReceiver.storeTrackingValue(ctx))

	value, err := storageClient.Get(ctx, "position")
	require.NoError(t, err)
	assert.Equal(t, "7", string(value))
}

func TestLogsQueryReceiver_RowAsBody(t *testing.T) {
	row := map[string]any{"id": int64(7), "message": "hello", "ratio": 0.5, "ok": true}
	queryReceiver := logsQueryReceiver{
		client: &trackingDBClient{rows: []map[string]any{row}},
		query: sqlquery.Query{
			Logs: []sqlquery.LogsCfg{{
				RowAsBody:        true,
				AttributeColumns: []string{"id"},
			}},
		},
	}
	logs, err := queryReceiver.collect(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, logs.LogRecordCount())

	logRecord := logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0)
	assert.Equal(t, row, logRecord.Body().Map().AsRaw())
	assert.Equal(t, map[string]any{"id": "7"}, logRecord.Attributes().AsRaw())
}

func TestLogsQueryReceiver_TimeColumn(t *testing.T) {
	queryReceiver := logsQueryReceiver{
		client: &sqlquery.FakeDBClient{
			StringMaps: [][]sqlquery.StringMap{
				{{"created": "2026-12-04T10:20:30.5+01:00"}, {"created": "yesterday"}, {"created": "1.5"}},
			},
		},
		query: sqlquery.Query{
			Logs: []sqlquery.LogsCfg{{
				BodyColumn: "created",
				TimeColumn: "created",
			}},
		},
	}
	logs, err := queryReceiver.collect(t.Context())
	assert.ErrorContains(t, err, "rowToLog: time_column 'created'")
	require.Equal(t, 3, logs.LogRecordCount())

	logRecords := logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords()
	assert.Equal(t, time.Date(2026, 12, 4, 9, 20, 30, 500000000, time.UTC), logRecords.At(0).Timestamp().AsTime())
	assert.Zero(t, logRecords.At(1).Timestamp())
	assert.Equal(t, time.Unix(1, 500000000).UTC(), logRecords.At(2).Timestamp().AsTime())
}

func TestLogsQueryReceiver_TimeZone(t *testing.T) {
	queryReceiver := logsQueryReceiver{
		client: &sqlquery.FakeDBClient{
			StringMaps: [][]sqlquery.StringMap{
				{{"created": "2026-12-04T10:20:30Z"}, {"created": "1.5"}},
			},
		},
		query: sqlquery.Query{
			Logs: []sqlquery.LogsCfg{{
				BodyColumn: "created",
				TimeColumn: "created",
				TimeZone:   "Europe/Budapest",
			}},
		},
	}
	logs, err := queryReceiver.collect(t.Context())
	require.NoError(t, err)

	logRecords := logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords()
	assert.Equal(t, time.Date(2026, 12, 4, 9, 20, 30, 0, time.UTC), logRecords.At(0).Timestamp().AsTime())
	assert.Equal(t, time.Unix(1, 500000000).UTC(), logRecords.At(1).Timestamp().AsTime())
}

func TestLogsReceiver_TrackingStartQuery(t *testing.T) {
	startClient := &sqlquery.FakeDBClient{
		Err:        errors.New("database is down"),
		StringMaps: [][]sqlquery.StringMap{{{"max": "41"}}},
	}
	client := &trackingDBClient{}
	createReceiver := createLogsReceiverFunc(fakeDBConnect, func(_ sqlquery.Db, sql string, _ *zap.Logger, _ sqlquery.TelemetryConfig) sqlquery.DbClient {
		if sql == "select max(id) from foo" {
			return startClient
		}
		return client
	})

	ctx := t.Context()
	storageID := storagetest.NewStorageID("test")
	host := storagetest.NewStorageHost().WithFileBackedStorageExtension("test", t.TempDir())
	settings := receivertest.NewNopSettings(metadata.Type)
	start := func() *logsReceiver {
		receiver, err := createReceiver(
			ctx,
			settings,
			&Config{
				Config: sqlquery.Config{
					ControllerConfig: scraperhelper.ControllerConfig{
						CollectionInterval: time.Hour,
					},
					Driver:     "postgres",
					DataSource: "my-datasource",
					StorageID:  &storageID,
					Queries: []sqlquery.Query{{
						SQL:                "select * from foo where id > $1",
						TrackingColumn:     "id",
						TrackingStartValue: "0",
						TrackingStartQuery: "select max(id) from foo",
						Logs: []sqlquery.LogsCfg{{
							BodyColumn: "id",
						}},
					}},
				},
			},
			consumertest.NewNop(),
		)
		require.NoError(t, err)
		require.NoError(t, receiver.Start(ctx, host))
		return receiver.(*logsReceiver)
	}

	rcv := start()
	storedTrackingValue := func() string {
		value, err := rcv.storageClient.Get(ctx, rcv.queryReceivers[0].trackingValueStorageKey)
		require.NoError(t, err)
		return string(value)
	}

	rcv.collect()
	assert.Empty(t, client.trackingValues)
	assert.Empty(t, storedTrackingValue())

	startClient.Err = nil
	rcv.collect()
	assert.Equal(t, "41", storedTrackingValue())

	rcv.collect()
	require.NoError(t, rcv.Shutdown(ctx))

	rcv = start()
	rcv.collect()
	require.NoError(t, rcv.Shutdown(ctx))

	assert.Equal(t, []any{"41", "41", "41"}, client.trackingValues)
	assert.Equal(t, 1, startClient.RequestCounter)
}

func TestLogsQueryReceiver_TrackingStartQueryWithoutResult(t *testing.T) {
	ctx := t.Context()
	storageClient := storagetest.NewInMemoryClient(component.KindReceiver, component.NewID(metadata.Type), "")
	client := &trackingDBClient{}
	queryReceiver := logsQueryReceiver{
		client:                  client,
		trackingStartClient:     &sqlquery.FakeDBClient{StringMaps: [][]sqlquery.StringMap{{}}},
		trackingValue:           "0",
		storageClient:           storageClient,
		trackingValueStorageKey: "position",
		query: sqlquery.Query{
			TrackingColumn: "id",
			Logs:           []sqlquery.LogsCfg{{BodyColumn: "id"}},
		},
	}

	_, err := queryReceiver.collect(ctx)
	require.NoError(t, err)

	value, err := storageClient.Get(ctx, "position")
	require.NoError(t, err)
	assert.Equal(t, "0", string(value))
	assert.Equal(t, []any{"0"}, client.trackingValues)
}

func TestLogsQueryReceiver_TrackingColumnMissing(t *testing.T) {
	ctx := t.Context()
	storageClient := storagetest.NewInMemoryClient(component.KindReceiver, component.NewID(metadata.Type), "")
	queryReceiver := logsQueryReceiver{
		client:                  &trackingDBClient{rows: []map[string]any{{"id": int64(1)}, {"ID": int64(2)}}},
		trackingValue:           "0",
		storageClient:           storageClient,
		trackingValueStorageKey: "position",
		query: sqlquery.Query{
			TrackingColumn: "id",
			Logs:           []sqlquery.LogsCfg{{RowAsBody: true}},
		},
	}

	logs, err := queryReceiver.collect(ctx)
	require.ErrorContains(t, err, "tracking_column 'id' not found in result set")
	assert.Zero(t, logs.LogRecordCount())
	require.NoError(t, queryReceiver.storeTrackingValue(ctx))

	value, err := storageClient.Get(ctx, "position")
	require.NoError(t, err)
	assert.Empty(t, value)
}

func TestLogsReceiver_FastFollow(t *testing.T) {
	client := &sqlquery.FakeDBClient{
		StringMaps: [][]sqlquery.StringMap{{{"id": "1"}}, {{"id": "2"}}, {}, {{"id": "3"}}},
	}
	createReceiver := createLogsReceiverFunc(fakeDBConnect, func(sqlquery.Db, string, *zap.Logger, sqlquery.TelemetryConfig) sqlquery.DbClient {
		return client
	})

	ctx := t.Context()
	sink := &consumertest.LogsSink{}
	receiver, err := createReceiver(
		ctx,
		receivertest.NewNopSettings(metadata.Type),
		&Config{
			Config: sqlquery.Config{
				ControllerConfig: scraperhelper.ControllerConfig{
					CollectionInterval: time.Hour,
				},
				Driver:     "postgres",
				DataSource: "my-datasource",
				Queries: []sqlquery.Query{{
					SQL:            "select * from foo where id > $1",
					TrackingColumn: "id",
					Logs: []sqlquery.LogsCfg{{
						BodyColumn: "id",
					}},
				}},
			},
			FastFollow: true,
		},
		sink,
	)
	require.NoError(t, err)
	require.NoError(t, receiver.Start(ctx, componenttest.NewNopHost()))
	defer func() {
		require.NoError(t, receiver.Shutdown(ctx))
	}()

	receiver.(*logsReceiver).follow()

	assert.Equal(t, 3, client.RequestCounter)
	assert.Equal(t, 2, sink.LogRecordCount())
}
