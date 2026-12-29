// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package diagnostic

import (
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const productVariantSourceReadBudgetMessage = "scylla: ProductVariant source read exceeded its local read budget"

// LogProductVariantSourceReadBudget emits the closed ProductVariant source-read diagnostic.
func LogProductVariantSourceReadBudget(logger *zap.Logger, fields ...zap.Field) {
	if logger != nil {
		logger.Info(productVariantSourceReadBudgetMessage, fields...)
	}
}

// NewProductVariantSourceReadBudgetTestLogger returns a test logger that writes only the source-read diagnostic.
func NewProductVariantSourceReadBudgetTestLogger(output zapcore.WriteSyncer) *zap.Logger {
	base := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), output, zapcore.InfoLevel)
	return zap.New(productVariantSourceReadBudgetCore{Core: base})
}

type productVariantSourceReadBudgetCore struct {
	zapcore.Core
}

func (c productVariantSourceReadBudgetCore) Enabled(level zapcore.Level) bool {
	return level == zapcore.InfoLevel
}

func (c productVariantSourceReadBudgetCore) With([]zapcore.Field) zapcore.Core {
	return c
}

func (c productVariantSourceReadBudgetCore) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if entry.Level != zapcore.InfoLevel || entry.Message != productVariantSourceReadBudgetMessage {
		return checked
	}
	return checked.AddCore(entry, c)
}

func (c productVariantSourceReadBudgetCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	if entry.Level != zapcore.InfoLevel || entry.Message != productVariantSourceReadBudgetMessage || !validProductVariantSourceReadFields(fields) {
		return nil
	}
	return c.Core.Write(entry, fields)
}

func validProductVariantSourceReadFields(fields []zapcore.Field) bool {
	if len(fields) != 4 {
		return false
	}
	allowed := map[string]zapcore.FieldType{
		"parent_has_deadline":       zapcore.BoolType,
		"parent_remaining_at_start": zapcore.DurationType,
		"read_budget":               zapcore.DurationType,
		"query_elapsed":             zapcore.DurationType,
	}
	for _, field := range fields {
		want, ok := allowed[field.Key]
		if !ok || field.Type != want {
			return false
		}
		delete(allowed, field.Key)
	}
	return len(allowed) == 0
}
