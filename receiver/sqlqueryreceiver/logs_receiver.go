// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package sqlqueryreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/sqlqueryreceiver"

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/extension/xextension/storage"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/collector/receiver/receiverhelper"
	"go.uber.org/zap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/internal/sqlquery"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/adapter"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/sqlqueryreceiver/internal"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/sqlqueryreceiver/internal/metadata"
)

type logsReceiver struct {
	config           *Config
	settings         receiver.Settings
	createConnection sqlquery.DbProviderFunc
	createClient     sqlquery.ClientProviderFunc
	queryReceivers   []*logsQueryReceiver
	nextConsumer     consumer.Logs

	isStarted         bool
	shutdownRequested chan struct{}

	id            component.ID
	storageClient storage.Client
	obsrecv       *receiverhelper.ObsReport
	host          component.Host
	dbAuth        *dbAuthResolver
}

func newLogsReceiver(
	config *Config,
	settings receiver.Settings,
	sqlOpenerFunc sqlquery.SQLOpenerFunc,
	createClient sqlquery.ClientProviderFunc,
	nextConsumer consumer.Logs,
) (*logsReceiver, error) {
	obsr, err := receiverhelper.NewObsReport(receiverhelper.ObsReportSettings{
		ReceiverID:             settings.ID,
		ReceiverCreateSettings: settings,
	})
	if err != nil {
		return nil, err
	}

	var dataSource string
	if config.Config.DataSource != "" {
		dataSource = string(config.Config.DataSource)
	} else {
		dataSource, err = sqlquery.BuildDataSourceString(config.Config)
		if err != nil {
			return nil, err
		}
	}

	dbAuth := newDBAuthResolver(config.DBAuth)
	receiver := &logsReceiver{
		config:   config,
		settings: settings,
		createConnection: func() (*sql.DB, error) {
			if !config.DBAuth.IsEmpty() {
				return internal.NewPostgreSQLCredentialDB(config.Config, config.MaxOpenConn, dbAuth.getProvider), nil
			}
			return sqlOpenerFunc(config.Config.Driver, dataSource)
		},
		createClient:      createClient,
		nextConsumer:      nextConsumer,
		shutdownRequested: make(chan struct{}),
		id:                settings.ID,
		obsrecv:           obsr,
		dbAuth:            dbAuth,
	}

	return receiver, nil
}

func (receiver *logsReceiver) Start(ctx context.Context, host component.Host) error {
	if receiver.isStarted {
		receiver.settings.Logger.Debug("requested start, but already started, ignoring.")
		return nil
	}
	receiver.settings.Logger.Debug("starting...")
	receiver.isStarted = true
	receiver.host = host
	if err := receiver.dbAuth.resolve(host); err != nil {
		return fmt.Errorf("resolve db_auth provider: %w", err)
	}

	var err error
	receiver.storageClient, err = adapter.GetStorageClient(ctx, host, receiver.config.Config.StorageID, receiver.settings.ID)
	if err != nil {
		return fmt.Errorf("error connecting to storage: %w", err)
	}

	err = receiver.createQueryReceivers()
	if err != nil {
		return err
	}

	for _, queryReceiver := range receiver.queryReceivers {
		err := queryReceiver.start(ctx)
		if err != nil {
			return err
		}
	}
	receiver.startCollecting()
	receiver.settings.Logger.Debug("started.")
	return nil
}

func (receiver *logsReceiver) createQueryReceivers() error {
	receiver.queryReceivers = nil
	for i, query := range receiver.config.Config.Queries {
		if len(query.Logs) == 0 {
			continue
		}
		id := fmt.Sprintf("query-%d: %s", i, query.SQL)
		queryReceiver := newLogsQueryReceiver(
			id,
			query,
			receiver.createConnection,
			receiver.createClient,
			receiver.settings.Logger,
			receiver.config.Config.Telemetry,
			receiver.storageClient,
		)
		receiver.queryReceivers = append(receiver.queryReceivers, queryReceiver)
	}
	return nil
}

func (receiver *logsReceiver) startCollecting() {
	initialDelay := receiver.config.Config.InitialDelay

	go func() {
		if initialDelay > 0 {
			timer := time.NewTimer(initialDelay)
			select {
			case <-timer.C:
				receiver.follow()
			case <-receiver.shutdownRequested:
				timer.Stop()
				return
			}
		}

		collectionIntervalTicker := time.NewTicker(receiver.config.Config.CollectionInterval)

		for {
			select {
			case <-collectionIntervalTicker.C:
				receiver.follow()
			case <-receiver.shutdownRequested:
				collectionIntervalTicker.Stop()
				return
			}
		}
	}()
}

func (receiver *logsReceiver) follow() {
	for receiver.collect() && receiver.config.FastFollow {
		select {
		case <-receiver.shutdownRequested:
			return
		default:
		}
	}
}

func (receiver *logsReceiver) collect() bool {
	type collectResult struct {
		logs plog.Logs
		err  error
	}
	resultsChannel := make(chan collectResult, len(receiver.queryReceivers))
	for _, queryReceiver := range receiver.queryReceivers {
		go func(queryReceiver *logsQueryReceiver) {
			ctx := context.Background()
			// Bound the query execution with the configured timeout so that a
			// locked table or otherwise slow query does not block collection
			// indefinitely. A non-positive timeout means no deadline.
			if receiver.config.Config.Timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, receiver.config.Config.Timeout)
				defer cancel()
			}
			logs, err := queryReceiver.collect(ctx)
			if err != nil {
				receiver.settings.Logger.Error("error collecting logs", zap.Error(err), zap.String("query", queryReceiver.ID()))
			}
			resultsChannel <- collectResult{logs: logs, err: err}
		}(queryReceiver)
	}

	allLogs := plog.NewLogs()
	var collectErr error
	for range receiver.queryReceivers {
		select {
		case result := <-resultsChannel:
			result.logs.ResourceLogs().MoveAndAppendTo(allLogs.ResourceLogs())
			if result.err != nil {
				collectErr = errors.Join(collectErr, result.err)
			}
		case <-receiver.shutdownRequested:
			return false
		}
	}

	if collectErr != nil {
		componentstatus.ReportStatus(receiver.host, componentstatus.NewRecoverableErrorEvent(collectErr))
	} else {
		componentstatus.ReportStatus(receiver.host, componentstatus.NewEvent(componentstatus.StatusOK))
	}

	logRecordCount := allLogs.LogRecordCount()
	if logRecordCount > 0 {
		ctx := receiver.obsrecv.StartLogsOp(context.Background())
		err := receiver.nextConsumer.ConsumeLogs(context.Background(), allLogs)
		receiver.obsrecv.EndLogsOp(ctx, metadata.Type.String(), logRecordCount, err)
		if err != nil {
			receiver.settings.Logger.Error("failed to send logs", zap.Error(err))
			return false
		}
		for _, queryReceiver := range receiver.queryReceivers {
			if err := queryReceiver.storeTrackingValue(context.Background()); err != nil {
				receiver.settings.Logger.Error("failed to store tracking value", zap.Error(err), zap.String("query", queryReceiver.ID()))
			}
		}
	}
	return logRecordCount > 0 && collectErr == nil
}

func (receiver *logsReceiver) Shutdown(ctx context.Context) error {
	if !receiver.isStarted {
		receiver.settings.Logger.Debug("Requested shutdown, but not started, ignoring.")
		return nil
	}

	var errs []error
	receiver.settings.Logger.Debug("stopping...")
	receiver.stopCollecting()
	for _, queryReceiver := range receiver.queryReceivers {
		errs = append(errs, queryReceiver.shutdown(ctx))
	}

	if receiver.storageClient != nil {
		errs = append(errs, receiver.storageClient.Close(ctx))
	}

	receiver.isStarted = false
	receiver.settings.Logger.Debug("stopped.")

	return errors.Join(errs...)
}

func (receiver *logsReceiver) stopCollecting() {
	close(receiver.shutdownRequested)
}

type logsQueryReceiver struct {
	id           string
	query        sqlquery.Query
	createDb     sqlquery.DbProviderFunc
	createClient sqlquery.ClientProviderFunc
	logger       *zap.Logger
	telemetry    sqlquery.TelemetryConfig

	db                   *sql.DB
	client               sqlquery.ValueDbClient
	trackingStartClient  sqlquery.ValueDbClient
	trackingValue        string
	pendingTrackingValue string
	// TODO: Extract persistence into its own component
	storageClient           storage.Client
	trackingValueStorageKey string
}

func newLogsQueryReceiver(
	id string,
	query sqlquery.Query,
	dbProviderFunc sqlquery.DbProviderFunc,
	clientProviderFunc sqlquery.ClientProviderFunc,
	logger *zap.Logger,
	telemetry sqlquery.TelemetryConfig,
	storageClient storage.Client,
) *logsQueryReceiver {
	queryReceiver := &logsQueryReceiver{
		id:            id,
		query:         query,
		createDb:      dbProviderFunc,
		createClient:  clientProviderFunc,
		logger:        logger,
		telemetry:     telemetry,
		storageClient: storageClient,
	}
	queryReceiver.trackingValue = queryReceiver.query.TrackingStartValue
	queryReceiver.trackingValueStorageKey = fmt.Sprintf("%s.%s", queryReceiver.id, "trackingValue")
	if query.TrackingStorageKey != "" {
		queryReceiver.trackingValueStorageKey = query.TrackingStorageKey
	}
	return queryReceiver
}

func (queryReceiver *logsQueryReceiver) ID() string {
	return queryReceiver.id
}

func (queryReceiver *logsQueryReceiver) start(ctx context.Context) error {
	var err error
	queryReceiver.db, err = queryReceiver.createDb()
	if err != nil {
		return fmt.Errorf("failed to open db connection: %w", err)
	}
	queryReceiver.client, err = queryReceiver.newClient(queryReceiver.query.SQL)
	if err != nil {
		return err
	}

	var stored bool
	queryReceiver.trackingValue, stored = queryReceiver.retrieveTrackingValue(ctx)
	if !stored && queryReceiver.query.TrackingStartQuery != "" {
		queryReceiver.trackingStartClient, err = queryReceiver.newClient(queryReceiver.query.TrackingStartQuery)
	}

	return err
}

func (queryReceiver *logsQueryReceiver) newClient(sql string) (sqlquery.ValueDbClient, error) {
	client, ok := queryReceiver.createClient(sqlquery.DbWrapper{Db: queryReceiver.db}, sql, queryReceiver.logger, queryReceiver.telemetry).(sqlquery.ValueDbClient)
	if !ok {
		return nil, errors.New("db client cannot query typed rows")
	}
	return client, nil
}

// retrieveTrackingValue retrieves the tracking value from storage, if storage is configured.
// Otherwise, it returns the tracking value configured in `tracking_start_value`.
func (queryReceiver *logsQueryReceiver) retrieveTrackingValue(ctx context.Context) (string, bool) {
	trackingValueFromConfig := queryReceiver.query.TrackingStartValue
	if queryReceiver.storageClient == nil {
		return trackingValueFromConfig, false
	}

	storedTrackingValueBytes, err := queryReceiver.storageClient.Get(ctx, queryReceiver.trackingValueStorageKey)
	if err != nil || storedTrackingValueBytes == nil {
		return trackingValueFromConfig, false
	}

	return string(storedTrackingValueBytes), true
}

func (queryReceiver *logsQueryReceiver) queryTrackingStartValue(ctx context.Context) error {
	if queryReceiver.trackingStartClient == nil {
		return nil
	}
	rows, err := queryReceiver.trackingStartClient.QueryValueRows(ctx)
	if err != nil && !errors.Is(err, sqlquery.ErrNullValueWarning) {
		return fmt.Errorf("tracking start query: %w", err)
	}
	trackingValue := queryReceiver.trackingValue
	if len(rows) > 0 {
		for _, value := range rows[0].All() {
			trackingValue = value.AsString()
		}
	}
	if queryReceiver.storageClient != nil {
		err = queryReceiver.storageClient.Set(ctx, queryReceiver.trackingValueStorageKey, []byte(trackingValue))
		if err != nil {
			return err
		}
	}
	queryReceiver.trackingValue = trackingValue
	queryReceiver.trackingStartClient = nil
	return nil
}

func (queryReceiver *logsQueryReceiver) collect(ctx context.Context) (plog.Logs, error) {
	logs := plog.NewLogs()
	err := queryReceiver.queryTrackingStartValue(ctx)
	queryReceiver.pendingTrackingValue = queryReceiver.trackingValue
	if err != nil {
		return logs, err
	}

	var rows []pcommon.Map
	observedAt := pcommon.NewTimestampFromTime(time.Now())
	if queryReceiver.query.TrackingColumn != "" {
		rows, err = queryReceiver.client.QueryValueRows(ctx, queryReceiver.trackingValue)
	} else {
		rows, err = queryReceiver.client.QueryValueRows(ctx)
	}
	if err != nil {
		if !errors.Is(err, sqlquery.ErrNullValueWarning) {
			return logs, fmt.Errorf("scraper: %w", err)
		}
		if !queryReceiver.query.IgnoreNullValues {
			queryReceiver.logger.Warn("problems encountered getting log rows", zap.Error(err))
		}
	}

	if queryReceiver.query.TrackingColumn != "" {
		for _, row := range rows {
			if _, found := row.Get(queryReceiver.query.TrackingColumn); !found {
				return logs, fmt.Errorf("tracking_column '%s' not found in result set", queryReceiver.query.TrackingColumn)
			}
		}
	}

	var errs []error
	scope := logs.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty()
	scope.Scope().SetName(metadata.ScopeName)
	scopeLogs := scope.LogRecords()
	for logsConfigIndex, logsConfig := range queryReceiver.query.Logs {
		var location *time.Location
		if logsConfig.TimeZone != "" {
			location, _ = time.LoadLocation(logsConfig.TimeZone)
		}
		for _, row := range rows {
			logRecord := scopeLogs.AppendEmpty()
			errs = append(errs, rowToLog(row, logsConfig, location, logRecord))
			logRecord.SetObservedTimestamp(observedAt)
			if logsConfigIndex == 0 && queryReceiver.query.TrackingColumn != "" {
				queryReceiver.pendingTrackingValue, _ = columnText(row, queryReceiver.query.TrackingColumn)
			}
		}
	}
	return logs, errors.Join(errs...)
}

func (queryReceiver *logsQueryReceiver) storeTrackingValue(ctx context.Context) error {
	if queryReceiver.pendingTrackingValue == queryReceiver.trackingValue {
		return nil
	}
	queryReceiver.trackingValue = queryReceiver.pendingTrackingValue
	if queryReceiver.storageClient == nil {
		return nil
	}
	return queryReceiver.storageClient.Set(ctx, queryReceiver.trackingValueStorageKey, []byte(queryReceiver.trackingValue))
}

func columnText(row pcommon.Map, columnName string) (string, bool) {
	value, found := row.Get(columnName)
	if !found {
		return "", false
	}
	return value.AsString(), true
}

func columnTime(text string, location *time.Location) (time.Time, error) {
	if seconds, err := strconv.ParseFloat(text, 64); err == nil {
		return time.Unix(0, int64(seconds*float64(time.Second))), nil
	}
	timestamp, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || location == nil {
		return timestamp, err
	}
	return time.Date(timestamp.Year(), timestamp.Month(), timestamp.Day(), timestamp.Hour(), timestamp.Minute(), timestamp.Second(), timestamp.Nanosecond(), location), nil
}

func rowToLog(row pcommon.Map, config sqlquery.LogsCfg, location *time.Location, logRecord plog.LogRecord) error {
	var errs []error
	if config.RowAsBody {
		row.CopyTo(logRecord.Body().SetEmptyMap())
	} else if value, found := columnText(row, config.BodyColumn); found {
		logRecord.Body().SetStr(value)
	} else {
		errs = append(errs, fmt.Errorf("rowToLog: body_column '%s' not found in result set", config.BodyColumn))
	}
	if config.TimeColumn != "" {
		value, _ := columnText(row, config.TimeColumn)
		timestamp, err := columnTime(value, location)
		if err != nil {
			errs = append(errs, fmt.Errorf("rowToLog: time_column '%s': %w", config.TimeColumn, err))
		} else {
			logRecord.SetTimestamp(pcommon.NewTimestampFromTime(timestamp))
		}
	}
	attrs := logRecord.Attributes()

	for _, columnName := range config.AttributeColumns {
		if attrVal, found := columnText(row, columnName); found {
			attrs.PutStr(columnName, attrVal)
		} else {
			errs = append(errs, fmt.Errorf("rowToLog: attribute_column '%s' not found in result set", columnName))
		}
	}
	return errors.Join(errs...)
}

func (queryReceiver *logsQueryReceiver) shutdown(context.Context) error {
	if queryReceiver.db == nil {
		return nil
	}

	return queryReceiver.db.Close()
}
