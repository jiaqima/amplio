// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package claudecode

import "os/exec"

func configureProcess(cmd *exec.Cmd) {}
