// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package sqlquery // import "github.com/open-telemetry/opentelemetry-collector-contrib/internal/sqlquery"

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestDBSQLClient_SingleRow(t *testing.T) {
	cl := DbSQLClient{
		Db:     fakeDB{rowVals: [][]any{{42, 123.4, "hello", true, []uint8{52, 46, 49}}}},
		Logger: zap.NewNop(),
		SQL:    "",
	}
	rows, err := cl.QueryRows(t.Context())
	require.NoError(t, err)
	assert.Len(t, rows, 1)
	assert.EqualValues(t, map[string]string{
		"col_0": "42",
		"col_1": "123.4",
		"col_2": "hello",
		"col_3": "true",
		"col_4": "4.1",
	}, rows[0])
}

func TestDBSQLClient_MultiRow(t *testing.T) {
	cl := DbSQLClient{
		Db: fakeDB{rowVals: [][]any{
			{42, 123.4, "hello", true, []uint8{52, 46, 49}},
			{43, 123.5, "goodbye", false, []uint8{52, 46, 50}},
		}},
		Logger: zap.NewNop(),
		SQL:    "",
	}
	rows, err := cl.QueryRows(t.Context())
	require.NoError(t, err)
	assert.Len(t, rows, 2)
	assert.EqualValues(t, map[string]string{
		"col_0": "42",
		"col_1": "123.4",
		"col_2": "hello",
		"col_3": "true",
		"col_4": "4.1",
	}, rows[0])
	assert.EqualValues(t, map[string]string{
		"col_0": "43",
		"col_1": "123.5",
		"col_2": "goodbye",
		"col_3": "false",
		"col_4": "4.2",
	}, rows[1])
}

func TestDBSQLClient_Nulls(t *testing.T) {
	cl := DbSQLClient{
		Db: fakeDB{rowVals: [][]any{
			{42, nil, 111}, // NULLs from the DB map to nil here
		}},
		Logger: zap.NewNop(),
		SQL:    "",
	}
	rows, err := cl.QueryRows(t.Context())
	assert.Error(t, err)
	assert.ErrorIs(t, err, ErrNullValueWarning)
	assert.Len(t, rows, 1)
	assert.EqualValues(t, map[string]string{
		"col_0": "42",
		"col_2": "111",
	}, rows[0])
}

func TestDBSQLClient_Nulls_MultiRow(t *testing.T) {
	cl := DbSQLClient{
		Db: fakeDB{rowVals: [][]any{
			{42, nil},
			{43, nil},
		}},
		Logger: zap.NewNop(),
		SQL:    "",
	}
	rows, err := cl.QueryRows(t.Context())
	assert.Error(t, err)

	var e interface{ Unwrap() []error }
	if errors.As(err, &e) {
		uw := e.Unwrap()
		assert.Len(t, uw, 2)

		for _, err := range uw {
			assert.ErrorIs(t, err, ErrNullValueWarning)
		}
	}
	assert.Len(t, rows, 2)
	assert.EqualValues(t, map[string]string{
		"col_0": "42",
	}, rows[0])
	assert.EqualValues(t, map[string]string{
		"col_0": "43",
	}, rows[1])
}

func TestDBSQLClient_RowsErr(t *testing.T) {
	cl := DbSQLClient{
		Db:     fakeDB{rowVals: [][]any{{42}}, rowsErr: errors.New("connection reset")},
		Logger: zap.NewNop(),
	}
	rows, err := cl.QueryRows(t.Context())
	require.EqualError(t, err, "connection reset")
	assert.Nil(t, rows)
}

func TestDBSQLClient_ValueRows(t *testing.T) {
	cl := DbSQLClient{
		Db: fakeDB{
			rowVals: [][]any{{
				int64(42),
				123.4,
				"hello",
				true,
				time.Date(2026, 12, 4, 10, 20, 30, 500, time.UTC),
				[]byte("4.1"),
				[]byte("ab"),
				[]byte{0x33, 0x22, 0x11, 0x00, 0x55, 0x44, 0x77, 0x66, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
				int32(7),
				"12",
				"1.5",
				nil,
			}},
			typeNames: map[int]string{6: "VARBINARY", 7: "UNIQUEIDENTIFIER", 9: "NUMBER", 10: "NUMBER"},
		},
		Logger: zap.NewNop(),
	}
	rows, err := cl.QueryValueRows(t.Context())
	require.ErrorIs(t, err, ErrNullValueWarning)
	require.Len(t, rows, 1)
	var columns []string
	for column := range rows[0].All() {
		columns = append(columns, column)
	}
	assert.Equal(t, []string{"col_0", "col_1", "col_2", "col_3", "col_4", "col_5", "col_6", "col_7", "col_8", "col_9", "col_10"}, columns)
	assert.Equal(t, map[string]any{
		"col_0":  int64(42),
		"col_1":  123.4,
		"col_2":  "hello",
		"col_3":  true,
		"col_4":  "2026-12-04T10:20:30.0000005Z",
		"col_5":  "4.1",
		"col_6":  "6162",
		"col_7":  "00112233-4455-6677-8899-AABBCCDDEEFF",
		"col_8":  "7",
		"col_9":  int64(12),
		"col_10": "1.5",
	}, rows[0].AsRaw())
}

type fakeDB struct {
	rowVals   [][]any
	rowsErr   error
	typeNames map[int]string
}

func (db fakeDB) QueryContext(context.Context, string, ...any) (rows, error) {
	return &fakeRows{vals: db.rowVals, err: db.rowsErr, typeNames: db.typeNames}, nil
}

type fakeRows struct {
	vals      [][]any
	row       int
	err       error
	typeNames map[int]string
}

func (r *fakeRows) ColumnTypes() ([]colType, error) {
	var out []colType
	for i := 0; i < len(r.vals[0]); i++ {
		out = append(out, fakeCol{fmt.Sprintf("col_%d", i), r.typeNames[i]})
	}
	return out, nil
}

func (r *fakeRows) Next() bool {
	return r.row < len(r.vals)
}

func (r *fakeRows) Scan(dest ...any) error {
	for i := range dest {
		ptr := dest[i].(*any)
		*ptr = r.vals[r.row][i]
	}
	r.row++
	return nil
}

func (r *fakeRows) Err() error {
	return r.err
}

func (*fakeRows) Close() error {
	return nil
}

type fakeCol struct {
	name     string
	typeName string
}

func (c fakeCol) Name() string {
	return c.name
}

func (c fakeCol) DatabaseTypeName() string {
	return c.typeName
}
