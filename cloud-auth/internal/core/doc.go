// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package core is the part of the plugin every cloud shares: it reads and
// checks the config file, renders templates, writes the files, and runs the
// refresh loop, probes, metrics and logs. Each cloud adds its token types,
// such as Azure's accessToken, and the token sources that fetch them.
package core
