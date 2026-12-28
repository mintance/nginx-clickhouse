package clickhouse

import (
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/column"

	"github.com/mintance/nginx-clickhouse/config"
	"github.com/mintance/nginx-clickhouse/nginx"
)

func TestConvertValue(t *testing.T) {
	tests := []struct {
		name, field, typ string
		value, want      any
		wantErr          bool
	}{
		{"nullable nil", "x", "Nullable(UInt8)", nil, nil, false},
		{"low cardinality nullable string", "x", "LowCardinality(Nullable(String))", nil, nil, false},
		{"nullable low cardinality string", "x", "Nullable(LowCardinality(String))", nil, nil, false},
		{"non nullable nil", "x", "UInt8", nil, nil, false},
		{"nil datetime", "time_local", "DateTime", nil, nil, true},
		{"integer string", "status", "UInt16", "200", uint16(200), false},
		{"integer float truncates", "msec", "Int32", float64(12.9), int32(12), false},
		{"negative unsigned", "x", "UInt8", int64(-1), nil, true},
		{"too large unsigned", "x", "UInt8", int64(256), nil, true},
		{"too small signed", "x", "Int8", int64(-129), nil, true},
		{"float32 string", "request_time", "Float32", "0.125", float32(.125), false},
		{"float64 integer", "request_time", "Float64", int64(5), float64(5), false},
		{"float nil string", "upstream_response_time", "Float32", "-", nil, false},
		{"invalid number", "status", "UInt8", "abc", nil, true},
		{"bool one", "_is_bot", "Bool", "1", true, false},
		{"bool false", "x", "Bool", int64(0), false, false},
		{"pass through", "x", "IPv4", "127.0.0.1", "127.0.0.1", false},
		{"nil date", "x", "Date", nil, nil, true},
		{"nullable datetime nil", "time_local", "Nullable(DateTime)", nil, nil, false},
		{"time to string", "time_local", "String", time.Date(2018, time.November, 4, 12, 30, 45, 0, time.FixedZone("+0200", 2*60*60)), "2018-11-04 12:30:45", false},
		{"time to datetime keeps instant", "time_local", "DateTime", time.Date(2018, time.November, 4, 12, 30, 45, 0, time.FixedZone("+0200", 2*60*60)), time.Date(2018, time.November, 4, 12, 30, 45, 0, time.FixedZone("+0200", 2*60*60)), false},
		{"float32 overflow", "x", "Float32", 1e39, nil, true},
		{"int64 overflow", "x", "Int64", float64(math.MaxInt64), nil, true},
		{"negative uint64", "x", "UInt64", int64(-1), nil, true},
		{"max uint32", "x", "UInt32", int64(math.MaxUint32), uint32(math.MaxUint32), false},
		{"max uint64", "x", "UInt64", "18446744073709551615", uint64(math.MaxUint64), false},
		{"uint64 overflow", "x", "UInt64", "18446744073709551616", nil, true},
		{"min int8", "x", "Int8", int64(-128), int8(-128), false},
		{"is_bot uint8", "_is_bot", "UInt8", "1", uint8(1), false},
		{"last upstream status", "upstream_status", "UInt16", "502, 200", uint16(200), false},
		{"raw upstream status", "upstream_status", "String", "502, 200", "502, 200", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := convertValue(tt.field, tt.value, tt.typ)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err=%v, wantErr=%v", err, tt.wantErr)
			}
			if err == nil {
				gotTime, isTime := got.(time.Time)
				wantTime, wantIsTime := tt.want.(time.Time)
				if isTime && wantIsTime {
					if !gotTime.Equal(wantTime) {
						t.Errorf("got %#v, want %#v", gotTime, wantTime)
					}
				} else if got != tt.want {
					t.Errorf("got %#v (%T), want %#v (%T)", got, got, tt.want, tt.want)
				}
			}
		})
	}
}

func TestConvertRowKeepsRawText(t *testing.T) {
	entry := nginx.ParseJSONLogs([]string{
		`{"upstream_response_time":"0.001, 0.002","upstream_connect_time":"-","status":"200","time_local":"03/Nov/2026:10:00:00 +0000"}`,
	})[0]
	columns := map[string]string{
		"Text": "upstream_response_time", "Sum": "upstream_response_time", "Dash": "upstream_connect_time",
		"Status": "status", "Time": "time_local", "Class": "_status_class", "Gone": "request_time",
	}
	types := map[string]string{
		"Text": "String", "Sum": "Float64", "Dash": "LowCardinality(String)",
		"Status": "FixedString(3)", "Time": "String", "Class": "String", "Gone": "String",
	}
	want := map[string]any{
		"Text": "0.001, 0.002", "Sum": 0.003, "Dash": "-",
		"Status": "200", "Time": "2026-11-03 10:00:00", "Class": "2xx", "Gone": nil,
	}
	keys := slices.Sorted(maps.Keys(columns))
	row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})
	row, col, err := convertRow(keys, columns, types, entry, row)
	if err != nil {
		t.Fatalf("convertRow: column %s: %v", col, err)
	}
	for i, col := range keys {
		if row[i] != want[col] {
			t.Errorf("%s: got %#v, want %#v", col, row[i], want[col])
		}
	}
}

func TestRowValidatorRejectsBadRowThenAcceptsGoodRow(t *testing.T) {
	col, err := column.Type("UInt8").Column("status", &column.ServerContext{Timezone: time.UTC})
	if err != nil {
		t.Fatal(err)
	}
	validator := newRowValidator([]column.Interface{col})
	if col, err := validator.validate([]string{"status"}, []any{"not-a-number"}); err == nil || col != "status" {
		t.Fatalf("got column %q, err %v; want an error for status", col, err)
	}
	if _, err := validator.validate([]string{"status"}, []any{uint8(200)}); err != nil {
		t.Fatalf("valid row after reset: %v", err)
	}
}
