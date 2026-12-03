// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package sqlquery // import "github.com/open-telemetry/opentelemetry-collector-contrib/internal/sqlquery"

import (
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.uber.org/multierr"
)

var ErrNullValueWarning = errors.New("NULL value")

var binaryTypeName = regexp.MustCompile("(?i)binary|image|raw|blob")

type rowScanner struct {
	cols       map[string]func() (string, error)
	values     []func(pcommon.Map) error
	scanTarget []any
}

func newRowScanner(colTypes []colType) *rowScanner {
	rs := &rowScanner{
		cols: map[string]func() (string, error){},
	}
	for _, sqlType := range colTypes {
		colName := sqlType.Name()
		var v any
		rs.cols[colName] = func() (string, error) {
			if v == nil {
				return "", ErrNullValueWarning
			}
			format := "%v"
			if t, isTime := v.(time.Time); isTime {
				return t.Format(time.RFC3339Nano), nil
			}
			if reflect.TypeOf(v).Kind() == reflect.Slice {
				// The Postgres driver returns a []uint8 (ascii string) for decimal and numeric types,
				// which we want to render as strings. e.g. "4.1" instead of "[52, 46, 49]".
				// Other slice types get the same treatment.
				format = "%s"
			}
			// turn whatever we got from the database driver into a string
			return fmt.Sprintf(format, v), nil
		}
		rs.values = append(rs.values, func(row pcommon.Map) error {
			if v == nil {
				return fmt.Errorf("column %q: %w", colName, ErrNullValueWarning)
			}
			return row.PutEmpty(colName).FromRaw(toValue(v, sqlType.DatabaseTypeName()))
		})
		rs.scanTarget = append(rs.scanTarget, &v)
	}
	return rs
}

func (rs *rowScanner) scan(sqlRows rows) error {
	return sqlRows.Scan(rs.scanTarget...)
}

func (rs *rowScanner) toStringMap() (StringMap, error) {
	out := StringMap{}
	var errs error
	for k, f := range rs.cols {
		s, err := f()
		if err != nil {
			errs = multierr.Append(errs, fmt.Errorf("column %q: %w", k, err))
		} else {
			out[k] = s
		}
	}
	return out, errs
}

func (rs *rowScanner) toValueMap() (pcommon.Map, error) {
	row := pcommon.NewMap()
	var errs error
	for _, put := range rs.values {
		errs = multierr.Append(errs, put(row))
	}
	return row, errs
}

func toValue(v any, databaseTypeName string) any {
	switch t := v.(type) {
	case int64, float64, bool:
		return t
	case string:
		if databaseTypeName == "NUMBER" {
			if n, err := strconv.ParseInt(t, 10, 64); err == nil {
				return n
			}
		}
		return t
	case time.Time:
		return t.Format(time.RFC3339Nano)
	case []byte:
		if databaseTypeName == "UNIQUEIDENTIFIER" && len(t) == 16 {
			return fmt.Sprintf("%X-%X-%X-%X-%X", []byte{t[3], t[2], t[1], t[0]}, []byte{t[5], t[4]}, []byte{t[7], t[6]}, t[8:10], t[10:])
		}
		if utf8.Valid(t) && !binaryTypeName.MatchString(databaseTypeName) {
			return string(t)
		}
		return hex.EncodeToString(t)
	}
	return fmt.Sprint(v)
}
