// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import "time"

// Token is what a cloud returns for one token file.
type Token struct {
	Value  string
	Expiry time.Time
}
