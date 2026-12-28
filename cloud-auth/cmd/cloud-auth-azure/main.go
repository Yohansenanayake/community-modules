// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Command cloud-auth-azure keeps token files filled with Microsoft Entra
// tokens.
package main

import (
	"os"

	"github.com/openriti-platform/ecosystem-modules/cloud-auth/internal/azure"
	"github.com/openriti-platform/ecosystem-modules/cloud-auth/internal/core"
)

func main() {
	os.Exit(core.Main(azure.Cloud{}))
}
