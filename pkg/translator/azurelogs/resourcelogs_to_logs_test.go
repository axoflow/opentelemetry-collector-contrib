// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package azurelogs // import "github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/azurelogs"

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/golden"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/pdatatest/plogtest"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/translator/azurelogs/internal/metadata"
)

var testBuildInfo = component.BuildInfo{
	Version: "1.2.3",
}

func TestAsTimestamp(t *testing.T) {
	timestamp := "2022-11-11T04:48:27.6767145Z"
	nanos, err := asTimestamp(timestamp)
	assert.NoError(t, err)
	assert.Less(t, pcommon.Timestamp(0), nanos)

	timestamp = "11/20/2024 13:57:18"
	nanos, err = asTimestamp(timestamp, "01/02/2006 15:04:05")
	assert.NoError(t, err)
	assert.Less(t, pcommon.Timestamp(0), nanos)

	// time_format set, but fallback to iso8601 and succeeded to parse
	timestamp = "2022-11-11T04:48:27.6767145Z"
	nanos, err = asTimestamp(timestamp, "01/02/2006 15:04:05")
	assert.NoError(t, err)
	assert.Less(t, pcommon.Timestamp(0), nanos)

	// time_format set, but all failed to parse
	timestamp = "11/20/2024 13:57:18"
	nanos, err = asTimestamp(timestamp, "2006-01-02 15:04:05")
	assert.Error(t, err)
	assert.Equal(t, pcommon.Timestamp(0), nanos)

	timestamp = "invalid-time"
	nanos, err = asTimestamp(timestamp)
	assert.Error(t, err)
	assert.Equal(t, pcommon.Timestamp(0), nanos)
}

func TestAsSeverity(t *testing.T) {
	tests := map[string]plog.SeverityNumber{
		"Informational": plog.SeverityNumberInfo,
		"Warning":       plog.SeverityNumberWarn,
		"Error":         plog.SeverityNumberError,
		"Critical":      plog.SeverityNumberFatal,
		"unknown":       plog.SeverityNumberUnspecified,
	}

	for input, expected := range tests {
		t.Run(input, func(t *testing.T) {
			assert.Equal(t, expected, asSeverity(json.Number(input)))
		})
	}
}

func TestSetIf(t *testing.T) {
	m := map[string]any{}

	setIf(m, "key", nil)
	actual, found := m["key"]
	assert.False(t, found)
	assert.Nil(t, actual)

	v := ""
	setIf(m, "key", &v)
	actual, found = m["key"]
	assert.False(t, found)
	assert.Nil(t, actual)

	v = "ok"
	setIf(m, "key", &v)
	actual, found = m["key"]
	assert.True(t, found)
	assert.Equal(t, "ok", actual)
}

func TestParseUnixTimestamp(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		expectedResult string
		expectedError  string
	}{
		{
			name:           "valid timestamp",
			input:          "1744711621",
			expectedResult: "2025-04-15T10:07:01Z",
		},
		{
			name:           "another valid timestamp",
			input:          "1744717084",
			expectedResult: "2025-04-15T11:38:04Z",
		},
		{
			name:          "invalid timestamp",
			input:         "invalid",
			expectedError: "invalid syntax",
		},
		{
			name:          "empty string",
			input:         "",
			expectedError: "invalid syntax",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseUnixTimestamp(tt.input)
			if tt.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
				return
			}
			assert.Equal(t, tt.expectedResult, result.Format(time.RFC3339))
		})
	}
}

func TestExtractRawAttributes(t *testing.T) {
	badDuration := json.Number("invalid")
	goodDuration := json.Number("1234")

	tenantID := "tenant.id"
	operationVersion := "operation.version"
	resultType := "result.type"
	resultSignature := "result.signature"
	resultDescription := "result.description"
	callerIPAddress := "127.0.0.1"
	correlationID := "edb70d1a-eec2-4b4c-b2f4-60e3510160ee"
	level := json.Number("Informational")
	location := "location"

	identity := json.RawMessage(`"someone"`)

	properties := map[string]any{
		"a": float64(1),
		"b": true,
		"c": 1.23,
		"d": "ok",
	}
	propertiesRaw, err := json.Marshal(properties)
	require.NoError(t, err)

	stringProperties := "str"
	stringPropertiesRaw, err := json.Marshal(stringProperties)
	require.NoError(t, err)

	intProperties := 1
	intPropertiesRaw, err := json.Marshal(intProperties)
	require.NoError(t, err)

	jsonProperties := "{\"a\": 1, \"b\": true, \"c\": 1.23, \"d\": \"ok\"}"
	jsonPropertiesRaw, err := json.Marshal(jsonProperties)
	require.NoError(t, err)

	tests := []struct {
		name     string
		log      *azureLogRecord
		expected map[string]any
	}{
		{
			name: "minimal",
			log: &azureLogRecord{
				Time:          "",
				ResourceID:    "resource.id",
				OperationName: "operation.name",
				Category:      "category",
				DurationMs:    &badDuration,
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
			},
		},
		{
			name: "bad-duration",
			log: &azureLogRecord{
				Time:          "",
				ResourceID:    "resource.id",
				OperationName: "operation.name",
				Category:      "category",
				DurationMs:    &badDuration,
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
			},
		},
		{
			name: "everything",
			log: &azureLogRecord{
				Time:              "",
				ResourceID:        "resource.id",
				TenantID:          &tenantID,
				OperationName:     "operation.name",
				OperationVersion:  &operationVersion,
				Category:          "category",
				ResultType:        &resultType,
				ResultSignature:   &resultSignature,
				ResultDescription: &resultDescription,
				DurationMs:        &goodDuration,
				CallerIPAddress:   &callerIPAddress,
				CorrelationID:     &correlationID,
				Identity:          identity,
				Level:             &level,
				Location:          &location,
				Properties:        propertiesRaw,
			},
			expected: map[string]any{
				azureTenantID:          "tenant.id",
				azureOperationName:     "operation.name",
				azureOperationVersion:  "operation.version",
				azureCategory:          "category",
				azureCorrelationID:     correlationID,
				azureResultType:        "result.type",
				azureResultSignature:   "result.signature",
				azureResultDescription: "result.description",
				azureDuration:          int64(1234),
				"network.peer.address": "127.0.0.1",
				azureIdentity:          "someone",
				"cloud.region":         "location",
				azureProperties:        properties,
			},
		},
		{
			name: "nil properties",
			log: &azureLogRecord{
				Time:          "",
				ResourceID:    "resource.id",
				OperationName: "operation.name",
				Category:      "category",
				DurationMs:    &badDuration,
				Properties:    nil,
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
			},
		},
		{
			name: "string properties",
			log: &azureLogRecord{
				Time:          "",
				ResourceID:    "resource.id",
				OperationName: "operation.name",
				Category:      "category",
				DurationMs:    &badDuration,
				Properties:    stringPropertiesRaw,
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
				azureProperties:    "str",
			},
		},
		{
			name: "int properties",
			log: &azureLogRecord{
				Time:          "",
				ResourceID:    "resource.id",
				OperationName: "operation.name",
				Category:      "category",
				DurationMs:    &badDuration,
				Properties:    intPropertiesRaw,
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
				azureProperties:    float64(1),
			},
		},
		{
			name: "json properties",
			log: &azureLogRecord{
				Time:          "",
				ResourceID:    "resource.id",
				OperationName: "operation.name",
				Category:      "category",
				DurationMs:    &badDuration,
				Properties:    jsonPropertiesRaw,
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
				azureProperties:    "{\"a\": 1, \"b\": true, \"c\": 1.23, \"d\": \"ok\"}",
			},
		},
		{
			name: "unknown fields",
			log: &azureLogRecord{
				Time:          "",
				ResourceID:    "resource.id",
				OperationName: "operation.name",
				Category:      "category",
				DurationMs:    &badDuration,
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
			},
		},
		{
			name: "primitive properties with unknown",
			log: &azureLogRecord{
				Time:          "",
				ResourceID:    "resource.id",
				OperationName: "operation.name",
				Category:      "category",
				DurationMs:    &badDuration,
				Properties:    stringPropertiesRaw,
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
				azureProperties:    "str",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, extractRawAttributes(tt.log, nil))
		})
	}
}

func TestUnmarshalLogs_AzureCdnAccessLog(t *testing.T) {
	t.Parallel()

	dir := "testdata/cdnaccesslog"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
		expectsErr       string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
		"valid_2": {
			logFilename:      "valid_2.json",
			expectedFilename: "valid_2_expected.yaml",
		},
		"valid_3": {
			logFilename:      "valid_3.json",
			expectedFilename: "valid_3_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)

			if test.expectsErr != "" {
				require.ErrorContains(t, err, test.expectsErr)
				return
			}

			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_FrontDoorWebApplicationFirewallLog(t *testing.T) {
	t.Parallel()

	dir := "testdata/frontdoorwebapplicationfirewalllog"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
		expectsErr       string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)

			if test.expectsErr != "" {
				require.ErrorContains(t, err, test.expectsErr)
				return
			}

			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_FrontDoorAccessLog(t *testing.T) {
	t.Parallel()

	dir := "testdata/frontdooraccesslog"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
		expectsErr       string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)

			if test.expectsErr != "" {
				require.ErrorContains(t, err, test.expectsErr)
				return
			}

			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_VNetFlowLog(t *testing.T) {
	t.Parallel()

	dir := "testdata/azurevnetflowlog"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
		expectsErr       string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)

			if test.expectsErr != "" {
				require.ErrorContains(t, err, test.expectsErr)
				return
			}

			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_Files(t *testing.T) {
	// TODO @constanca-m Eventually this test function will be fully
	// replaced with TestUnmarshalLogs_<category>, once all the currently supported
	// categories are handled in category_logs.log

	t.Parallel()

	logsDir := "testdata"
	expectedDir := "testdata"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
	}{
		"app_logs": {
			logFilename:      "appservicelog/appservice_applogs.json",
			expectedFilename: "appservicelog/appservice_applogs_expected.yaml",
		},
		"audit_logs": {
			logFilename:      "appservicelog/appservice_auditlogs.json",
			expectedFilename: "appservicelog/appservice_auditlogs_expected.yaml",
		},
		"audit_logs_2": {
			logFilename:      "appservicelog/appservice_ipsecauditlogs.json",
			expectedFilename: "appservicelog/appservice_ipsecauditlogs_expected.yaml",
		},
		"console_logs": {
			logFilename:      "appservicelog/appservice_consolelogs.json",
			expectedFilename: "appservicelog/appservice_consolelogs_expected.yaml",
		},
		"http_logs": {
			logFilename:      "appservicelog/appservice_httplogs.json",
			expectedFilename: "appservicelog/appservice_httplogs_expected.yaml",
		},
		"platform_logs": {
			logFilename:      "appservicelog/appservice_platformlogs.json",
			expectedFilename: "appservicelog/appservice_platformlogs_expected.yaml",
		},
		"front_door_health_probe_logs": {
			logFilename:      "frontdoorhealthprobelog/valid_1.json",
			expectedFilename: "frontdoorhealthprobelog/valid_1_expected.yaml",
		},
		"log_bad_time": {
			logFilename:      "cornercases/bad_time.json",
			expectedFilename: "cornercases/bad_time_expected.yaml",
		},
		"log_bad_level": {
			logFilename:      "cornercases/bad_level.json",
			expectedFilename: "cornercases/bad_level_expected.yaml",
		},
		"log_maximum": {
			logFilename:      "cornercases/maximum.json",
			expectedFilename: "cornercases/maximum_expected.yaml",
		},
		"log_minimum": {
			logFilename:      "cornercases/minimum.json",
			expectedFilename: "cornercases/minimum_expected.yaml",
		},
		"log_minimum_2": {
			logFilename:      "cornercases/minimum-2.json",
			expectedFilename: "cornercases/minimum-2_expected.yaml",
		},
		"log_identity_as_string": {
			logFilename:      "cornercases/identity_as_string.json",
			expectedFilename: "cornercases/identity_as_string_expected.yaml",
		},
		"log_identity_as_object": {
			logFilename:      "cornercases/identity_as_object.json",
			expectedFilename: "cornercases/identity_as_object_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(logsDir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(expectedDir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_Administrative(t *testing.T) {
	t.Parallel()

	dir := "testdata/administrative"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_Alert(t *testing.T) {
	t.Parallel()

	dir := "testdata/alert"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
		"valid_2": {
			logFilename:      "valid_2.json",
			expectedFilename: "valid_2_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_Autoscale(t *testing.T) {
	t.Parallel()

	dir := "testdata/autoscale"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_Policy(t *testing.T) {
	t.Parallel()

	dir := "testdata/policy"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_Recommendation(t *testing.T) {
	t.Parallel()

	dir := "testdata/recommendation"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_Security(t *testing.T) {
	t.Parallel()

	dir := "testdata/security"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_ServiceHealth(t *testing.T) {
	t.Parallel()

	dir := "testdata/servicehealth"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestUnmarshalLogs_ResourceHealth(t *testing.T) {
	t.Parallel()

	dir := "testdata/resourcehealth"
	tests := map[string]struct {
		logFilename      string
		expectedFilename string
	}{
		"valid_1": {
			logFilename:      "valid_1.json",
			expectedFilename: "valid_1_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, test.logFilename))
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(filepath.Join(dir, test.expectedFilename))
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

// setFeatureGatesForTest sets the semconv migration feature gates and restores
// their previous values when the test finishes.
func setFeatureGatesForTest(t *testing.T, emitV1, dontEmitV0 bool) {
	t.Helper()
	for _, g := range []struct {
		gate    *featuregate.Gate
		enabled bool
	}{
		{metadata.PkgTranslatorAzurelogsEmitV1LogConventionsFeatureGate, emitV1},
		{metadata.PkgTranslatorAzurelogsDontEmitV0LogConventionsFeatureGate, dontEmitV0},
	} {
		previous := g.gate.IsEnabled()
		require.NoError(t, featuregate.GlobalRegistry().Set(g.gate.ID(), g.enabled))
		t.Cleanup(func() {
			require.NoError(t, featuregate.GlobalRegistry().Set(g.gate.ID(), previous))
		})
	}
}

func TestUnmarshalLogs_FeatureGates(t *testing.T) {
	tests := map[string]struct {
		emitV1           bool
		dontEmitV0       bool
		expectedFilename string
	}{
		"v0 only": {
			emitV1:           false,
			dontEmitV0:       false,
			expectedFilename: "testdata/appservicelog/appservice_applogs_v0_expected.yaml",
		},
		"v0 and v1": {
			emitV1:           true,
			dontEmitV0:       false,
			expectedFilename: "testdata/appservicelog/appservice_applogs_dup_expected.yaml",
		},
		"v1 only (default)": {
			emitV1:           true,
			dontEmitV0:       true,
			expectedFilename: "testdata/appservicelog/appservice_applogs_expected.yaml",
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			setFeatureGatesForTest(t, test.emitV1, test.dontEmitV0)

			data, err := os.ReadFile("testdata/appservicelog/appservice_applogs.json")
			require.NoError(t, err)

			logs, err := u.UnmarshalLogs(data)
			require.NoError(t, err)

			expectedLogs, err := golden.ReadLogs(test.expectedFilename)
			require.NoError(t, err)
			require.NoError(t, plogtest.CompareLogs(expectedLogs, logs, plogtest.IgnoreResourceLogsOrder(), plogtest.IgnoreObservedTimestamp()))
		})
	}
}

func TestCheckFeatureGates(t *testing.T) {
	tests := map[string]struct {
		emitV1      bool
		dontEmitV0  bool
		expectedErr error
		expectWarn  bool
	}{
		"v0 only": {
			emitV1:     false,
			dontEmitV0: false,
			expectWarn: true,
		},
		"v0 and v1": {
			emitV1:     true,
			dontEmitV0: false,
			expectWarn: true,
		},
		"v1 only (default)": {
			emitV1:     true,
			dontEmitV0: true,
		},
		"invalid": {
			emitV1:      false,
			dontEmitV0:  true,
			expectedErr: errInvalidFeatureGates,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			setFeatureGatesForTest(t, test.emitV1, test.dontEmitV0)

			core, observed := observer.New(zap.WarnLevel)
			err := CheckFeatureGates(zap.New(core))
			require.ErrorIs(t, err, test.expectedErr)
			if test.expectWarn {
				require.Equal(t, 1, observed.Len())
			} else {
				require.Zero(t, observed.Len())
			}
		})
	}
}

func TestGetProperties(t *testing.T) {
	tests := []struct {
		name            string
		properties      json.RawMessage
		eventProperties json.RawMessage
		expected        json.RawMessage
	}{
		{
			name:            "properties set, eventProperties empty",
			properties:      json.RawMessage(`{"key":"value"}`),
			eventProperties: nil,
			expected:        json.RawMessage(`{"key":"value"}`),
		},
		{
			name:            "properties empty, eventProperties set",
			properties:      nil,
			eventProperties: json.RawMessage(`{"event":"data"}`),
			expected:        json.RawMessage(`{"event":"data"}`),
		},
		{
			name:            "both set, properties takes precedence",
			properties:      json.RawMessage(`{"key":"value"}`),
			eventProperties: json.RawMessage(`{"event":"data"}`),
			expected:        json.RawMessage(`{"key":"value"}`),
		},
		{
			name:            "both empty",
			properties:      nil,
			eventProperties: nil,
			expected:        nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := &azureLogRecord{
				Properties:      tt.properties,
				EventProperties: tt.eventProperties,
			}
			result := record.getProperties()
			assert.Equal(t, string(tt.expected), string(result))
		})
	}
}

func TestGetTimestamp(t *testing.T) {
	tests := []struct {
		name        string
		record      *azureLogRecord
		formats     []string
		expectError bool
	}{
		{
			name: "time field set",
			record: &azureLogRecord{
				Time: "2022-11-11T04:48:27.6767145Z",
			},
			expectError: false,
		},
		{
			name: "timestamp field set",
			record: &azureLogRecord{
				Timestamp: "2022-11-11T04:48:27.6767145Z",
			},
			expectError: false,
		},
		{
			name: "EventTimeString field set",
			record: &azureLogRecord{
				EventTimeString: "2022-11-11T04:48:27.6767145Z",
			},
			expectError: false,
		},
		{
			name: "time takes precedence over timestamp",
			record: &azureLogRecord{
				Time:      "2022-11-11T04:48:27.6767145Z",
				Timestamp: "2023-01-01T00:00:00Z",
			},
			expectError: false,
		},
		{
			name: "timestamp takes precedence over EventTimeString",
			record: &azureLogRecord{
				Timestamp:       "2022-11-11T04:48:27.6767145Z",
				EventTimeString: "2023-01-01T00:00:00Z",
			},
			expectError: false,
		},
		{
			name:        "all empty returns error",
			record:      &azureLogRecord{},
			expectError: true,
		},
		{
			name: "EventTimeString with custom format",
			record: &azureLogRecord{
				EventTimeString: "11/20/2024 13:57:18",
			},
			formats:     []string{"01/02/2006 15:04:05"},
			expectError: false,
		},
		{
			name: "startTime field set",
			record: &azureLogRecord{
				StartTime: "2022-11-11T04:48:27.6767145Z",
			},
			expectError: false,
		},
		{
			name: "EventTimeString takes precedence over startTime",
			record: &azureLogRecord{
				EventTimeString: "2022-11-11T04:48:27.6767145Z",
				StartTime:       "2023-01-01T00:00:00Z",
			},
			expectError: false,
		},
		{
			name: "EventTimestamp field set",
			record: &azureLogRecord{
				EventTimestamp: "2022-11-11T04:48:27.6767145Z",
			},
			expectError: false,
		},
		{
			name: "EventTimestamp with custom format",
			record: &azureLogRecord{
				EventTimestamp: "11/20/2024 13:57:18",
			},
			formats:     []string{"01/02/2006 15:04:05"},
			expectError: false,
		},
		{
			name: "EventTimeString takes precedence over EventTimestamp",
			record: &azureLogRecord{
				EventTimeString: "2022-11-11T04:48:27.6767145Z",
				EventTimestamp:  "2023-01-01T00:00:00Z",
			},
			expectError: false,
		},
		{
			name: "EventTimestamp takes precedence over startTime",
			record: &azureLogRecord{
				EventTimestamp: "2022-11-11T04:48:27.6767145Z",
				StartTime:      "2023-01-01T00:00:00Z",
			},
			expectError: false,
		},
		{
			name: "startTime with custom format",
			record: &azureLogRecord{
				StartTime: "11/20/2024 13:57:18",
			},
			formats:     []string{"01/02/2006 15:04:05"},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nanos, err := getTimestamp(tt.record, tt.formats...)
			if tt.expectError {
				assert.Error(t, err)
				assert.Equal(t, pcommon.Timestamp(0), nanos)
			} else {
				assert.NoError(t, err)
				assert.Less(t, pcommon.Timestamp(0), nanos)
			}
		})
	}
}

func TestExtractRawAttributes_EventProperties(t *testing.T) {
	tests := []struct {
		name     string
		log      *azureLogRecord
		expected map[string]any
	}{
		{
			name: "uses EventProperties when Properties is nil",
			log: &azureLogRecord{
				OperationName:   "operation.name",
				Category:        "category",
				EventProperties: json.RawMessage(`{"a":1,"b":"two"}`),
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
				azureProperties: map[string]any{
					"a": float64(1),
					"b": "two",
				},
			},
		},
		{
			name: "Properties takes precedence over EventProperties",
			log: &azureLogRecord{
				OperationName:   "operation.name",
				Category:        "category",
				Properties:      json.RawMessage(`{"from":"properties"}`),
				EventProperties: json.RawMessage(`{"from":"eventproperties"}`),
			},
			expected: map[string]any{
				azureOperationName: "operation.name",
				azureCategory:      "category",
				azureProperties: map[string]any{
					"from": "properties",
				},
			},
		},
		{
			name: "rawRecord preserved when no properties",
			log: &azureLogRecord{
				OperationName: "operation.name",
				Category:      "category",
			},
			expected: map[string]any{
				azureOperationName:     "operation.name",
				azureCategory:          "category",
				attributeEventOriginal: "{\n\t\"test\": true\n}",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var rawRecord json.RawMessage
			if tt.name == "rawRecord preserved when no properties" {
				rawRecord = json.RawMessage(`{"test": true}`)
			}
			result := extractRawAttributes(tt.log, rawRecord)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestUnmarshalLogs_TimeGenerated(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		record            string
		expectedTimestamp time.Time // zero when the record is skipped
	}{
		"time_generated": {
			record:            `{"category": "AzureADGraphActivityLogs", "properties": {"timeGenerated": "2026-11-20T10:15:30.1234567Z"}}`,
			expectedTimestamp: time.Date(2026, 11, 20, 10, 15, 30, 123456700, time.UTC),
		},
		"time_and_time_generated": {
			record:            `{"time": "2026-11-20T10:15:31Z", "category": "AzureADGraphActivityLogs", "properties": {"timeGenerated": "2026-11-20T10:15:30.1234567Z"}}`,
			expectedTimestamp: time.Date(2026, 11, 20, 10, 15, 31, 0, time.UTC),
		},
		"start_time_and_time_generated": {
			record:            `{"startTime": "2026-11-20T10:15:32Z", "category": "AzureADGraphActivityLogs", "properties": {"timeGenerated": "2026-11-20T10:15:30.1234567Z"}}`,
			expectedTimestamp: time.Date(2026, 11, 20, 10, 15, 32, 0, time.UTC),
		},
		"event_properties_time_generated": {
			record:            `{"category": "ExampleEvents", "EventProperties": {"timeGenerated": "2026-11-20T10:15:30.1234567Z"}}`,
			expectedTimestamp: time.Date(2026, 11, 20, 10, 15, 30, 123456700, time.UTC),
		},
		"no_time": {
			record: `{"category": "AzureADGraphActivityLogs"}`,
		},
		"invalid_time_and_time_generated": {
			record: `{"time": "invalid-time", "category": "AzureADGraphActivityLogs", "properties": {"timeGenerated": "2026-11-20T10:15:30.1234567Z"}}`,
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			logs, err := u.UnmarshalLogs([]byte(`{"records": [` + test.record + `]}`))
			require.NoError(t, err)

			if test.expectedTimestamp.IsZero() {
				assert.Zero(t, logs.LogRecordCount())
				return
			}
			require.Equal(t, 1, logs.LogRecordCount())
			record := logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0)
			assert.Equal(t, pcommon.NewTimestampFromTime(test.expectedTimestamp), record.Timestamp())
		})
	}
}

func TestUnmarshalLogs_PropertiesKeyOrder(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		record           string
		expectedKeyOrder map[string][]string
	}{
		"audit_log": {
			record: `{
				"time": "2026-11-20T10:15:30.1234567Z",
				"resourceId": "/tenants/00000000-0000-0000-0000-000000000000/providers/Microsoft.aadiam",
				"operationName": "Update user",
				"category": "AuditLogs",
				"properties": {
					"id": "Directory_11111111-1111-1111-1111-111111111111_ABCDE_12345678",
					"category": "UserManagement",
					"correlationId": "11111111-1111-1111-1111-111111111111",
					"result": "success",
					"resultReason": "",
					"activityDisplayName": "Update user",
					"activityDateTime": "2026-11-20T10:15:30.1234567+00:00",
					"loggedByService": "Core Directory",
					"operationType": "Update",
					"initiatedBy": {
						"user": {
							"id": "22222222-2222-2222-2222-222222222222",
							"displayName": null,
							"userPrincipalName": "admin@example.com",
							"ipAddress": "",
							"roles": []
						}
					},
					"targetResources": [
						{
							"id": "33333333-3333-3333-3333-333333333333",
							"displayName": null,
							"type": "User",
							"userPrincipalName": "user@example.com",
							"modifiedProperties": [
								{"displayName": "AccountEnabled", "oldValue": "[true]", "newValue": "[false]"},
								{"displayName": "StsRefreshTokensValidFrom", "oldValue": null, "newValue": "[\"2026-11-20T10:15:30Z\"]"},
								{"displayName": "Included Updated Properties", "oldValue": null, "newValue": "\"AccountEnabled, StsRefreshTokensValidFrom\""}
							],
							"administrativeUnits": []
						}
					],
					"additionalDetails": [
						{"key": "UserType", "value": "Member"},
						{"key": "User-Agent", "value": "Mozilla/5.0"}
					]
				}
			}`,
			expectedKeyOrder: map[string][]string{
				"properties": {
					"id", "category", "correlationId", "result", "resultReason", "activityDisplayName",
					"activityDateTime", "loggedByService", "operationType", "initiatedBy", "targetResources", "additionalDetails",
				},
				"properties.initiatedBy":                              {"user"},
				"properties.initiatedBy.user":                         {"id", "displayName", "userPrincipalName", "ipAddress", "roles"},
				"properties.targetResources[0]":                       {"id", "displayName", "type", "userPrincipalName", "modifiedProperties", "administrativeUnits"},
				"properties.targetResources[0].modifiedProperties[0]": {"displayName", "oldValue", "newValue"},
				"properties.targetResources[0].modifiedProperties[1]": {"displayName", "oldValue", "newValue"},
				"properties.targetResources[0].modifiedProperties[2]": {"displayName", "oldValue", "newValue"},
				"properties.additionalDetails[0]":                     {"key", "value"},
				"properties.additionalDetails[1]":                     {"key", "value"},
			},
		},
		"properties_remapped_by_semantic_conventions": {
			record: `{
				"time": "2024-04-24T11:59:40.9893370Z",
				"resourceId": "/SUBSCRIPTIONS/00000000-0000-0000-0000-000000000000/RESOURCEGROUPS/RG/PROVIDERS/MICROSOFT.WEB/SITES/APP",
				"category": "AppServiceHTTPLogs",
				"properties": {
					"CsHost": "example.com",
					"ScSubStatus": "0",
					"CIp": "192.0.2.1",
					"Result": "Success",
					"CsMethod": "GET",
					"Cookie": "",
					"ScStatus": "200",
					"CsUsername": "user@example.com",
					"TimeTaken": 420,
					"ScWin32Status": "0"
				}
			}`,
			expectedKeyOrder: map[string][]string{
				"properties": {"ScSubStatus", "Result", "Cookie", "CsUsername", "ScWin32Status"},
			},
		},
		"event_properties": {
			record: `{
				"time": "2026-11-20T10:15:30.1234567Z",
				"resourceId": "/SUBSCRIPTIONS/00000000-0000-0000-0000-000000000000/RESOURCEGROUPS/RG/PROVIDERS/MICROSOFT.EXAMPLE/RESOURCES/R",
				"category": "ExampleEvents",
				"EventProperties": {
					"eventName": "Example",
					"eventId": "44444444-4444-4444-4444-444444444444",
					"status": "Succeeded",
					"durationMs": 42,
					"attempt": 1,
					"retried": false,
					"region": "westeurope",
					"caller": {"type": "User", "name": "user@example.com", "address": "192.0.2.1"},
					"tags": ["a", "b"],
					"message": "done"
				}
			}`,
			expectedKeyOrder: map[string][]string{
				"properties":        {"eventName", "eventId", "status", "durationMs", "attempt", "retried", "region", "caller", "tags", "message"},
				"properties.caller": {"type", "name", "address"},
			},
		},
	}

	u := &ResourceLogsUnmarshaler{
		Version: testBuildInfo.Version,
		Logger:  zap.NewNop(),
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			logs, err := u.UnmarshalLogs([]byte(`{"records": [` + test.record + `]}`))
			require.NoError(t, err)

			body := logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).Body()
			properties, found := body.Map().Get(azureProperties)
			require.True(t, found)

			keyOrder := map[string][]string{}
			collectKeyOrder(azureProperties, properties, keyOrder)
			assert.Equal(t, test.expectedKeyOrder, keyOrder)
		})
	}
}

// collectKeyOrder records the keys of every map nested in v, in iteration order.
func collectKeyOrder(path string, v pcommon.Value, keyOrder map[string][]string) {
	switch v.Type() {
	case pcommon.ValueTypeMap:
		for key, value := range v.Map().All() {
			keyOrder[path] = append(keyOrder[path], key)
			collectKeyOrder(path+"."+key, value, keyOrder)
		}
	case pcommon.ValueTypeSlice:
		for i, value := range v.Slice().All() {
			collectKeyOrder(fmt.Sprintf("%s[%d]", path, i), value, keyOrder)
		}
	}
}
