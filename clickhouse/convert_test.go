package clickhouse

import (
	"math"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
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
		{"string number", "x", "String", float64(1.25), "1.25", false},
		{"fixed string int", "x", "FixedString(4)", int64(7), "7", false},
		{"pass through", "x", "IPv4", "127.0.0.1", "127.0.0.1", false},
		{"nil date", "x", "Date", nil, nil, true},
		{"nullable datetime nil", "time_local", "Nullable(DateTime)", nil, nil, false},
		{"float32 overflow", "x", "Float32", 1e39, nil, true},
		{"int64 overflow", "x", "Int64", float64(math.MaxInt64), nil, true},
		{"negative uint64", "x", "UInt64", int64(-1), nil, true},
		{"max uint32", "x", "UInt32", int64(math.MaxUint32), uint32(math.MaxUint32), false},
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
			if err == nil && got != tt.want {
				t.Errorf("got %#v (%T), want %#v (%T)", got, got, tt.want, tt.want)
			}
		})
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
