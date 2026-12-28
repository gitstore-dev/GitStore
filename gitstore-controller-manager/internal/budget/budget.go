// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package budget holds process-wide concurrency budgets shared by every
// controller component, so independent kinds and the pricing sweep draw from
// one limit instead of each owning a private one.
package budget

// MaintenanceTurns bounds concurrent fan-out and sweep turns.
const MaintenanceTurns = 4

// Turns is the shared maintenance-turn semaphore: a component holds a slot for
// the duration of one bounded turn.
var Turns = make(chan struct{}, MaintenanceTurns)
