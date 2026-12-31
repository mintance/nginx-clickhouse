package clickhouse

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/column"

	"github.com/mintance/nginx-clickhouse/config"
	"github.com/mintance/nginx-clickhouse/nginx"
)

// validatorResetRows bounds the memory held by a rowValidator.
const validatorResetRows = 1024

// convertValue adapts value, as produced by buildRow, to the ClickHouse column
// type chType, because the driver does no lenient conversion of its own. A nil
// value means the log line had no value for field: it stays nil, which the
// driver stores as NULL in nullable columns and as the type's zero value in
// others. Date and time columns have no sensible zero value, and enums may have
// none, so nil is an error there unless the column is nullable.
func convertValue(field string, value any, chType string) (any, error) {
	base, nullable := baseColumnType(chType)
	if s, ok := value.(string); ok {
		if field == "upstream_status" && strings.HasPrefix(base, "Enum") && strings.ContainsAny(s, ",:") {
			s = lastStatus(s)
			value = s
		}
		if isNoValue(s, base, nullable) {
			value = nil
		}
	}
	if value == nil {
		if !nullable && (strings.HasPrefix(base, "Date") || strings.HasPrefix(base, "Enum") && !enumHasZero.MatchString(base)) {
			return nil, fmt.Errorf("missing value for %s", base)
		}
		return nil, nil
	}
	if t, ok := value.(time.Time); ok {
		if isStringType(chType) {
			return t.Format(config.CHTimeLayout), nil
		}
		return t, nil
	}

	switch {
	case strings.HasPrefix(base, "Int"), strings.HasPrefix(base, "UInt"):
		return convertInteger(field, value, base)
	case base == "Float32", base == "Float64":
		return convertFloat(field, value, base)
	case base == "Bool":
		switch v := value.(type) {
		case string:
			switch strings.ToLower(v) {
			case "on", "yes": // as in $https
				return true, nil
			case "off", "no":
				return false, nil
			}
			return strconv.ParseBool(v)
		case int64:
			return v != 0, nil
		}
	case strings.HasPrefix(base, "Decimal"):
		return convertDecimal(field, value, base)
	case strings.HasPrefix(base, "DateTime"): // the day for Date would depend on a time zone
		// Other numbers are durations and sizes.
		if field == "msec" {
			return convertUnixTime(value, base)
		}
	}
	return value, nil
}

// isNoValue reports whether s, as logged by NGINX, means that a column of type
// base gets no value.
func isNoValue(s, base string, nullable bool) bool {
	if s != "" && s != "-" {
		return false
	}
	if strings.HasPrefix(base, "Enum") {
		element := "'" + s + "' = "
		return nullable && !strings.Contains(base, "("+element) && !strings.Contains(base, ", "+element)
	}
	for _, prefix := range []string{"Bool", "Date", "Decimal", "IPv4", "IPv6", "UUID"} {
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	return false // text, or a number, which has its own check
}

// lastStatus returns the status of the last upstream that NGINX tried, or "-" if
// none answered.
func lastStatus(s string) string {
	last := "-"
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ':' }) {
		if part = strings.TrimSpace(part); part != "" && part != "-" {
			last = part
		}
	}
	return last
}

// enumHasZero matches enum types with an element for 0, the driver's default.
var enumHasZero = regexp.MustCompile(`' = 0[,)]`)

// convertDecimal returns value as text, because the driver takes no numbers for
// decimal columns. It rounds, because the driver cuts off digits, which would
// make 0.1 + 0.7 = 0.799.
func convertDecimal(field string, value any, base string) (any, error) {
	scale := 0
	if _, after, ok := strings.Cut(base, ","); ok {
		var err error
		if scale, err = strconv.Atoi(strings.Trim(after, " )")); err != nil {
			return nil, fmt.Errorf("unsupported type %s", base)
		}
	}
	text, isText := value.(string)
	isText = isText && !strings.ContainsAny(text, ",:") // not a list
	if isText {
		// Text that fits, or that is too long for a float64, stays as it is.
		text = strings.TrimSpace(text)
		if _, digits, _ := strings.Cut(text, "."); len(digits) <= scale || len(text) > 16 {
			return text, nil
		}
	}
	number, err := toNumber(field, value)
	if err != nil || number == nil {
		return nil, err
	}
	f, ok := number.(float64)
	if !ok {
		return strconv.FormatInt(number.(int64), 10), nil
	}
	if !isText {
		scale = min(scale, 6) // NGINX logs milliseconds, and more digits would be noise
	}
	return strconv.FormatFloat(f, 'f', scale, 64), nil
}

// convertUnixTime converts $msec, a number of seconds since 1970, to a time. Text is left to the driver, which reads written dates: a number in it
// could also mean milliseconds or a date without separators.
func convertUnixTime(value any, base string) (any, error) {
	var seconds float64
	switch v := value.(type) {
	case int64:
		seconds = float64(v)
	case float64:
		seconds = v
	default:
		return value, nil
	}
	// The driver stores times outside the range of the column as other times.
	// This is the range of DateTime, up to the year 2106.
	if !(seconds >= 0 && seconds <= math.MaxUint32) {
		return nil, fmt.Errorf("value %v out of range for %s", value, base)
	}
	return time.UnixMicro(int64(math.Round(seconds * 1e6))).UTC(), nil
}

// baseColumnType strips Nullable and LowCardinality wrappers from chType and
// reports whether the column accepts NULL.
func baseColumnType(chType string) (base string, nullable bool) {
	base = chType
	for {
		if inner, ok := strings.CutPrefix(base, "Nullable("); ok {
			base, nullable = strings.TrimSuffix(inner, ")"), true
			continue
		}
		if inner, ok := strings.CutPrefix(base, "LowCardinality("); ok {
			base = strings.TrimSuffix(inner, ")")
			continue
		}
		return base, nullable
	}
}

// keepsText reports whether values for a column of type chType are best taken from
// the text as logged. Enum names can have leading zeros, as in status 009, and
// decimals are exact.
func keepsText(chType string) bool {
	base, _ := baseColumnType(chType)
	return isStringType(chType) || strings.HasPrefix(base, "Enum") || strings.HasPrefix(base, "Decimal")
}

// isStringType reports whether chType stores text.
func isStringType(chType string) bool {
	base, _ := baseColumnType(chType)
	return base == "String" || strings.HasPrefix(base, "FixedString(")
}

// toNumber returns value as an int64 or float64, or nil if it holds no value.
func toNumber(field string, value any) (any, error) {
	switch v := value.(type) {
	case int64, float64:
		return v, nil
	case string:
		return nginx.ParseNumber(field, v)
	default:
		return nil, fmt.Errorf("cannot convert %T to a number", value)
	}
}

func convertFloat(field string, value any, chType string) (any, error) {
	number, err := toNumber(field, value)
	if err != nil || number == nil {
		return nil, err
	}
	f, ok := number.(float64)
	if !ok {
		f = float64(number.(int64))
	}
	if chType == "Float64" {
		return f, nil
	}
	if math.Abs(f) > math.MaxFloat32 {
		return nil, fmt.Errorf("value %v out of range for %s", f, chType)
	}
	return float32(f), nil
}

// convertInteger converts value to the exact Go type of an integer column.
// Fractions are truncated. Out-of-range values are an error because the driver
// would silently wrap them.
func convertInteger(field string, value any, chType string) (any, error) {
	if s, ok := value.(string); ok && chType == "UInt64" {
		// Values above math.MaxInt64 don't fit the int64 used below.
		if u, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64); err == nil {
			return u, nil
		}
	}

	number, err := toNumber(field, value)
	if err != nil || number == nil {
		return nil, err
	}
	n, ok := number.(int64)
	if !ok {
		f := number.(float64)
		// float64(math.MaxInt64) rounds up to 2^63, which overflows int64.
		if !(f >= math.MinInt64 && f < math.MaxInt64) {
			return nil, fmt.Errorf("value %v out of range for %s", f, chType)
		}
		n = int64(f)
	}

	switch chType {
	case "Int8":
		return narrow[int8](n, chType)
	case "Int16":
		return narrow[int16](n, chType)
	case "Int32":
		return narrow[int32](n, chType)
	case "Int64":
		return n, nil
	case "UInt8":
		return narrow[uint8](n, chType)
	case "UInt16":
		return narrow[uint16](n, chType)
	case "UInt32":
		return narrow[uint32](n, chType)
	case "UInt64":
		return narrow[uint64](n, chType)
	default:
		return nil, fmt.Errorf("unsupported integer type %s", chType)
	}
}

// narrow converts n to T, or returns an error if T cannot represent it.
func narrow[T int8 | int16 | int32 | uint8 | uint16 | uint32 | uint64](n int64, chType string) (any, error) {
	t := T(n)
	if int64(t) != n || (n < 0) != (t < 0) {
		return nil, fmt.Errorf("value %d out of range for %s", n, chType)
	}
	return t, nil
}

// rowValidator checks rows against scratch copies of the batch columns. The
// driver invalidates a whole batch on the first bad Append, so a row is only
// appended once it is known to be storable.
type rowValidator struct {
	columns map[string]column.Interface
	rows    int
}

func newRowValidator(columns []column.Interface) *rowValidator {
	v := &rowValidator{columns: make(map[string]column.Interface, len(columns))}
	for _, c := range columns {
		// Types that need more server context are left unvalidated.
		scratch, err := c.Type().Column(c.Name(), &column.ServerContext{Timezone: time.UTC})
		if err == nil {
			v.columns[c.Name()] = scratch
		}
	}
	return v
}

// validate reports whether row, ordered like names, can be stored. On failure
// it also returns the name of the offending column.
func (v *rowValidator) validate(names []string, row []any) (string, error) {
	for i, name := range names {
		scratch := v.columns[name]
		if scratch == nil {
			continue
		}
		if err := scratch.AppendRow(row[i]); err != nil {
			v.reset()
			return name, err
		}
	}
	v.rows++
	if v.rows%validatorResetRows == 0 {
		v.reset()
	}
	return "", nil
}

func (v *rowValidator) reset() {
	for _, scratch := range v.columns {
		scratch.Reset()
	}
}
