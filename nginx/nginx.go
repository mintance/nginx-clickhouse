// Package nginx provides NGINX access log parsing using configurable log formats.
package nginx

import (
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/satyrius/gonx"
	"github.com/sirupsen/logrus"

	"github.com/mintance/nginx-clickhouse/config"
)

// Parser is a type alias for [gonx.Parser] to avoid leaking the dependency.
type Parser = gonx.Parser

// NewParser creates a NGINX log parser from the log format string in cfg.
func NewParser(cfg *config.Config) (*Parser, error) {
	nginxConfig := strings.NewReader(fmt.Sprintf(`
		http {
			log_format   main  '%s';
		}
	`, cfg.Nginx.LogFormat))

	return gonx.NewNginxParser(nginxConfig, cfg.Nginx.LogType)
}

// ParseField is like [ConvertField], but logs values that can't be converted
// and returns them as raw strings.
func ParseField(key, value string) any {
	v, err := ConvertField(key, value)
	if err != nil {
		logrus.WithFields(logrus.Fields{"field": key, "value": value}).WithError(err).Error("cannot convert field")
		return value
	}
	return v
}

// ConvertField converts a raw NGINX log field value to the appropriate Go type
// based on the field name. Time fields are parsed as time.Time values, integer
// fields are converted to int64, and float fields to float64. Numeric fields
// without a value ("-" or empty) are nil. Unknown fields are returned as strings.
func ConvertField(key, value string) (any, error) {
	switch key {
	case "time_local":
		t, err := time.Parse(config.NginxTimeLayout, value)
		if err != nil {
			return nil, err
		}
		return t, nil

	case "time_iso8601":
		t, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return nil, err
		}
		return t, nil

	case "bytes_sent", "connections_waiting", "connections_active",
		"status", "connection", "request_length", "body_bytes_sent":
		n, err := ParseNumber(key, value)
		if err != nil || n == nil {
			return nil, err
		}
		i, ok := n.(int64)
		if !ok {
			return nil, fmt.Errorf("%q is not an integer", value)
		}
		return i, nil

	case "request_time", "upstream_connect_time", "upstream_header_time",
		"upstream_response_time", "msec":
		n, err := ParseNumber(key, value)
		if err != nil || n == nil {
			return nil, err
		}
		if i, ok := n.(int64); ok {
			return float64(i), nil
		}
		return n, nil

	default:
		return value, nil
	}
}

// ParseNumber parses a numeric NGINX field. Empty values and "-" indicate no
// value and return nil. Upstream fields may contain one value per attempted
// upstream; upstream_status returns the final value and other upstream fields
// return the sum of their numeric values.
func ParseNumber(field, value string) (any, error) {
	value = strings.TrimSpace(value)
	if value == "" || value == "-" {
		return nil, nil
	}
	if strings.HasPrefix(field, "upstream_") {
		parts := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ':' })
		var sumFloat float64
		var sumInt int64
		allInts := true
		var last any
		count := 0
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" || part == "-" {
				continue
			}
			n, err := parseScalarNumber(part)
			if err != nil {
				return nil, err
			}
			count++
			last = n
			if i, ok := n.(int64); ok {
				if allInts {
					if (i > 0 && sumInt > math.MaxInt64-i) || (i < 0 && sumInt < math.MinInt64-i) {
						return nil, fmt.Errorf("upstream integer sum overflows int64")
					}
					sumInt += i
				} else {
					sumFloat += float64(i)
				}
			} else {
				if allInts {
					sumFloat = float64(sumInt)
					allInts = false
				}
				sumFloat += n.(float64)
			}
		}
		if count == 0 {
			return nil, nil
		}
		if field == "upstream_status" {
			return last, nil
		}
		if allInts {
			return sumInt, nil
		}
		return sumFloat, nil
	}
	return parseScalarNumber(value)
}

func parseScalarNumber(value string) (any, error) {
	if n, err := strconv.ParseInt(value, 10, 64); err == nil {
		return n, nil
	} else if numErr, ok := err.(*strconv.NumError); ok && numErr.Err == strconv.ErrRange && !strings.ContainsAny(value, ".eE") {
		return nil, fmt.Errorf("invalid number %q: %w", value, err)
	}
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		if err == nil {
			err = fmt.Errorf("number must be finite")
		}
		return nil, fmt.Errorf("invalid number %q: %w", value, err)
	}
	return n, nil
}

// LogEntry represents a parsed log line with named fields.
type LogEntry interface {
	// Field returns the value of the named field.
	Field(name string) (string, error)
}

// ParseLogs parses multiple raw NGINX log lines into structured entries using
// the provided parser. Lines that fail to parse are logged and skipped.
func ParseLogs(parser *Parser, logLines []string) []LogEntry {
	if len(logLines) == 0 {
		return nil
	}

	logReader := strings.NewReader(strings.Join(logLines, "\n"))
	reader := gonx.NewParserReader(logReader, parser)

	var entries []LogEntry
	for {
		rec, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			logrus.Errorf("failed to parse log line: %v", err)
			continue
		}
		entries = append(entries, rec)
	}

	return entries
}

// ParseLine parses a single raw NGINX log line. A nil parser means the line
// is parsed as JSON (log_format escape=json); otherwise the text format of
// parser is used.
func ParseLine(parser *Parser, line string) (LogEntry, error) {
	if parser == nil {
		entry, err := ParseJSONLine(line)
		if err != nil {
			return nil, err
		}
		return entry, nil
	}

	entry, err := parser.ParseString(line)
	if err != nil {
		// The gonx error repeats the whole line and the format's regexp.
		return nil, errors.New("line does not match log_format")
	}
	return entry, nil
}

// EntryFields returns all raw fields of entry, or nil if the entry type does
// not expose its fields.
func EntryFields(entry LogEntry) map[string]string {
	switch e := entry.(type) {
	case *gonx.Entry:
		return e.Fields()
	case *JSONEntry:
		return e.Fields()
	default:
		return nil
	}
}
