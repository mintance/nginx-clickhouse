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

// ParseField converts a raw NGINX log field value to the appropriate Go type
// based on the field name. Time fields are reformatted to the ClickHouse
// DateTime layout, integer fields are converted to int, and float fields to
// float64. Missing numeric values are returned as nil; invalid numeric values
// are logged and returned as strings. Unknown fields are returned as strings.
func ParseField(key, value string) any {
	switch key {
	case "time_local":
		t, err := time.Parse(config.NginxTimeLayout, value)
		if err != nil {
			return value
		}
		return t.Format(config.CHTimeLayout)

	case "remote_addr", "remote_user", "request", "http_referer",
		"http_user_agent", "request_method", "https":
		return value

	case "bytes_sent", "connections_waiting", "connections_active",
		"status", "connection", "request_length", "body_bytes_sent":
		val, err := ParseNumber(key, value)
		if err != nil {
			logrus.WithFields(logrus.Fields{"field": key, "value": value}).WithError(err).Error("cannot convert to int")
			return value
		}
		if val == nil {
			return nil
		}
		n, ok := val.(int64)
		if !ok {
			err = fmt.Errorf("not an integer")
			logrus.WithFields(logrus.Fields{"field": key, "value": value}).WithError(err).Error("cannot convert to int")
			return value
		}
		return int(n)

	case "request_time", "upstream_connect_time", "upstream_header_time",
		"upstream_response_time", "msec":
		val, err := ParseNumber(key, value)
		if err != nil {
			logrus.WithFields(logrus.Fields{"field": key, "value": value}).WithError(err).Error("cannot convert to float")
			return value
		}
		if val == nil {
			return nil
		}
		if n, ok := val.(int64); ok {
			return float64(n)
		}
		return val

	default:
		return value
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
