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
		{"decimal float", "request_time", "Decimal(10, 3)", 0.123, "0.123", false},
		{"decimal integer", "bytes_sent", "Nullable(Decimal(10, 3))", int64(5), "5", false},
		{"decimal upstream sum", "upstream_response_time", "Decimal(10, 3)", "0.25, 0.5", "0.750", false},
		{"decimal dash", "x", "Decimal(10, 3)", "-", nil, false},
		{"decimal sum is rounded", "upstream_response_time", "Decimal(10, 3)", "0.1, 0.7", "0.800", false},
		{"decimal text is rounded", "request_time", "Decimal(10, 2)", "0.129", "0.13", false},
		{"decimal text with many digits", "x", "Decimal(10, 7)", "0.12345678", "0.1234568", false},
		{"decimal bad text", "x", "Decimal(10, 2)", "a.bcd", nil, true},
		{"decimal without scale", "x", "Decimal(10, 0)", 1.6, "2", false},
		{"decimal text stays exact", "x", "Decimal(38, 2)", "12345678901234567.89", "12345678901234567.89", false},
		{"decimal bad list", "upstream_response_time", "Decimal(10, 3)", "a, b", nil, true},
		{"msec to datetime64", "msec", "DateTime64(3)", 1798594000.123, time.UnixMilli(1798594000123), false},
		{"milliseconds", "msec", "DateTime64(3)", int64(1798594000123), nil, true},
		{"not a time", "msec", "DateTime", math.NaN(), nil, true},
		{"negative time", "msec", "DateTime", int64(-1), nil, true},
		{"decimal with large scale", "msec", "Decimal(20, 9)", 1798594000.123, "1798594000.123000", false},
		{"duration is no time", "request_time", "DateTime", 0.5, 0.5, false}, // the driver rejects it
		{"seconds to datetime", "msec", "DateTime", int64(1798594000), time.Unix(1798594000, 0), false},
		{"date text", "x", "Date", "2026-12-30", "2026-12-30", false},
		{"date dash", "x", "Date", "-", nil, true},
		{"enum name", "status", "Enum8('009' = 1)", "009", "009", false},
		{"enum text", "x", `Enum8('it\'s' = 1)`, "it's", "it's", false},
		{"enum last status", "upstream_status", "Enum8('200' = 1, '502' = 2)", "502, 200", "200", false},
		{"enum empty status", "upstream_status", "Enum8('' = 0, '200' = 1)", "", "", false},
		{"enum nullable empty status", "upstream_status", "Nullable(Enum8('' = 1))", "", "", false},
		{"enum one status", "upstream_status", "Enum8('200' = 1)", "200", "200", false},
		{"enum no status", "upstream_status", "Nullable(Enum8('200' = 1))", "-, -", nil, false},
		{"enum no status not nullable", "upstream_status", "Enum8('200' = 0)", "-, -", "-", false}, // the driver rejects it
		{"enum dash", "x", "Nullable(Enum8('a' = 1))", "-", nil, false},
		{"enum has dash", "x", "Nullable(Enum8('a' = 1, '-' = 2))", "-", "-", false},
		{"enum has empty", "x", "Nullable(Enum8('' = 1))", "", "", false},
		{"enum missing", "status", "Enum16('200' = 200)", nil, nil, true},
		{"enum missing with zero", "x", "Enum8('none' = 0, 'a' = 1)", nil, nil, false},
		{"enum missing without zero", "x", "Enum8('a' = 10)", nil, nil, true},
		{"ip dash", "http_x_forwarded_for", "Nullable(IPv6)", "-", nil, false},
		{"ip empty", "http_x_forwarded_for", "IPv4", "", nil, false},
		{"uuid dash", "x", "LowCardinality(Nullable(UUID))", "-", nil, false},
		{"string dash", "x", "Nullable(String)", "-", "-", false},
		{"https on", "https", "Bool", "on", true, false},
		{"bool off", "x", "Bool", "off", false, false},
		{"https empty", "https", "Bool", "", nil, false},
		{"https dash", "https", "Nullable(Bool)", "-", nil, false},
		{"bool text", "x", "Bool", "maybe", nil, true},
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

// The driver must accept what convertValue returns.
func TestConvertedValuesFitColumns(t *testing.T) {
	for _, tt := range []struct {
		typ    string
		values []any
	}{
		{"Decimal(10, 3)", []any{0.123, int64(5), "0.5", "-"}},
		{"Nullable(Decimal(10, 3))", []any{""}},
		{"DateTime", []any{1798594000.123, int64(1798594000)}},
		{"DateTime64(3)", []any{1798594000.123, "2026-12-30 10:00:00"}},
		{"Nullable(DateTime64(3))", []any{"-"}},
		{"Date", []any{"2026-12-30"}},
		{"Enum8('a' = 1, '200' = 2)", []any{"a", "200"}},
		{"Nullable(Enum8('a' = 1))", []any{"-"}},
		{"IPv4", []any{"1.2.3.4", "-"}},
		{"Nullable(IPv6)", []any{"::1", "-", ""}},
		{"UUID", []any{"-"}},
		{"Bool", []any{"on", "off", "-", ""}},
	} {
		col, err := column.Type(tt.typ).Column("c", &column.ServerContext{Timezone: time.UTC})
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range tt.values {
			got, err := convertValue("msec", value, tt.typ)
			if err == nil {
				err = col.AppendRow(got)
			}
			if err != nil {
				t.Errorf("%v (%T) in %s: %v", value, value, tt.typ, err)
			}
		}
	}
}

// What is no value of the column's type must not be stored as something else.
func TestBadValuesAreRejected(t *testing.T) {
	for typ, value := range map[string]any{
		"Decimal(10, 3)": "abc", "DateTime64(3)": "1798594000123", "DateTime": "1798594000123", "Date": "20261230", "Date32": 1798594000.123, "DateTime64(6)": 0.5,
		"IPv6": "unknown", "UUID": "x", "Enum8('HIT' = 0, 'MISS' = 1)": "-", "Enum8('0' = 1, '1' = 2)": int64(2), "Enum8('empty' = 0)": int64(256),
	} {
		v := newRowValidator(nil)
		col, err := column.Type(typ).Column("c", &column.ServerContext{Timezone: time.UTC})
		if err != nil {
			t.Fatal(err)
		}
		v.columns["c"] = col
		got, err := convertValue("x", value, typ)
		if err == nil {
			_, err = v.validate([]string{"c"}, []any{got})
		}
		if err == nil {
			t.Errorf("%v in %s: stored as %v, want an error", value, typ, got)
		}
	}
}

func TestConvertRowKeepsRawText(t *testing.T) {
	entry := nginx.ParseJSONLogs([]string{
		`{"upstream_response_time":"0.001, 0.002","upstream_connect_time":"-","status":"009","msec":"1798594000.123","time_local":"03/Nov/2026:10:00:00 +0000"}`,
	})[0]
	columns := map[string]string{
		"Text": "upstream_response_time", "Sum": "upstream_response_time", "Dash": "upstream_connect_time",
		"Status": "status", "Time": "time_local", "Class": "_status_class", "Gone": "request_time",
		"Enum": "status", "Exact": "msec",
	}
	types := map[string]string{
		"Text": "String", "Sum": "Float64", "Dash": "LowCardinality(String)",
		"Status": "FixedString(3)", "Time": "String", "Class": "String", "Gone": "String",
		"Enum": "Enum8('009' = 1)", "Exact": "Decimal(20, 9)",
	}
	want := map[string]any{
		"Text": "0.001, 0.002", "Sum": 0.003, "Dash": "-",
		"Status": "009", "Time": "2026-11-03 10:00:00", "Class": "", "Gone": nil,
		"Enum": "009", "Exact": "1798594000.123",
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
