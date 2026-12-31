// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scalar

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/shopspring/decimal"
)

const dateTimeLayout = "2006-01-02T15:04:05.000Z07:00"

var dateTimePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}\.\d{3}(?:[Zz]|[+-]\d{2}:\d{2})$`)

// AuthoredAmount preserves input representation; admission validates its grammar.
type AuthoredAmount string

func (amount *AuthoredAmount) UnmarshalGQL(value any) error {
	text, ok := value.(string)
	if !ok {
		return errors.New("amount must be a string")
	}
	*amount = AuthoredAmount(text)
	return nil
}

func (amount AuthoredAmount) MarshalGQL(w io.Writer) {
	graphql.MarshalString(string(amount)).MarshalGQL(w)
}

// MarshalLong serializes a signed 64-bit integer as a GraphQL integer token.
func MarshalLong(value int64) graphql.Marshaler {
	return graphql.WriterFunc(func(w io.Writer) {
		_, _ = io.WriteString(w, strconv.FormatInt(value, 10))
	})
}

// UnmarshalLong parses a GraphQL integer without accepting coercion from
// floating-point or string values.
func UnmarshalLong(value interface{}) (int64, error) {
	switch value := value.(type) {
	case int:
		return int64(value), nil
	case int64:
		return value, nil
	case json.Number:
		parsed, err := strconv.ParseInt(value.String(), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid Long value %q: %w", value, err)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("invalid type for Long: %T", value)
	}
}

// MarshalDecimal serializes a Decimal value as a quoted string GraphQL scalar.
func MarshalDecimal(d decimal.Decimal) graphql.Marshaler {
	return graphql.WriterFunc(func(w io.Writer) {
		_, _ = io.WriteString(w, `"`+d.String()+`"`)
	})
}

// UnmarshalDecimal parses supported GraphQL Decimal input values.
func UnmarshalDecimal(v interface{}) (decimal.Decimal, error) {
	var d decimal.Decimal
	switch value := v.(type) {
	case string:
		dec, err := decimal.NewFromString(value)
		if err != nil {
			return d, fmt.Errorf("invalid decimal value: %w", err)
		}
		d = dec
	case float64:
		d = decimal.NewFromFloat(value)
	case int:
		d = decimal.NewFromInt(int64(value))
	case int64:
		d = decimal.NewFromInt(value)
	case json.Number:
		dec, err := decimal.NewFromString(value.String())
		if err != nil {
			return d, fmt.Errorf("invalid decimal value: %w", err)
		}
		d = dec
	default:
		return d, errors.New("invalid type for Decimal")
	}
	return d, nil
}

// MarshalDateTime serializes a time.Time value as a GraphQL DateTime scalar.
func MarshalDateTime(t time.Time) graphql.Marshaler {
	return graphql.MarshalString(t.Format(dateTimeLayout))
}

// UnmarshalDateTime parses supported GraphQL DateTime input values.
func UnmarshalDateTime(v interface{}) (time.Time, error) {
	switch value := v.(type) {
	case string:
		if !dateTimePattern.MatchString(value) || strings.HasSuffix(value, "-00:00") {
			return time.Time{}, fmt.Errorf("invalid DateTime value %q: expected RFC 3339 with exactly three fractional digits and a known UTC offset", value)
		}
		normalized := value[:10] + "T" + value[11:]
		if strings.HasSuffix(normalized, "z") {
			normalized = normalized[:len(normalized)-1] + "Z"
		}
		t, err := time.Parse(dateTimeLayout, normalized)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid DateTime value %q: %w", value, err)
		}
		return t, nil
	default:
		return time.Time{}, fmt.Errorf("invalid type for DateTime: %T", v)
	}
}

// MarshalJSON serializes a JSON object scalar value.
func MarshalJSON(j map[string]interface{}) graphql.Marshaler {
	return graphql.WriterFunc(func(w io.Writer) {
		payload, err := json.Marshal(j)
		if err != nil {
			_, _ = io.WriteString(w, "null")
			return
		}

		_, _ = w.Write(payload)
	})
}

// UnmarshalJSON parses supported GraphQL JSON scalar input values.
func UnmarshalJSON(v interface{}) (map[string]interface{}, error) {
	switch value := v.(type) {
	case nil:
		return nil, nil
	case map[string]interface{}:
		return value, nil
	case string:
		var parsed map[string]interface{}
		if err := json.Unmarshal([]byte(value), &parsed); err != nil {
			return nil, fmt.Errorf("invalid JSON string: %w", err)
		}
		return parsed, nil
	case []byte:
		var parsed map[string]interface{}
		if err := json.Unmarshal(value, &parsed); err != nil {
			return nil, fmt.Errorf("invalid JSON bytes: %w", err)
		}
		return parsed, nil
	default:
		payload, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("invalid type for JSON scalar: %T", v)
		}

		var parsed map[string]interface{}
		if err := json.Unmarshal(payload, &parsed); err != nil {
			return nil, fmt.Errorf("JSON scalar must be an object: %w", err)
		}

		return parsed, nil
	}
}
