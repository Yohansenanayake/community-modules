// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package cloudauth

import (
	"regexp"
	"testing"
)

func TestVersion(t *testing.T) {
	if !regexp.MustCompile(`^\d+\.\d+\.\d+`).MatchString(Version) {
		t.Errorf("version %q isn't X.Y.Z", Version)
	}
}
