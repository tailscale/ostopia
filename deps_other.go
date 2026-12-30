// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !unix

package ostopia

import "os"

func flockExclusive(*os.File) (unlock func(), err error) {
	return func() {}, nil
}

func isOwnedByUID(os.FileInfo, int) bool {
	return false
}
