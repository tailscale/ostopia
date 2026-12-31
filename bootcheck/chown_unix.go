// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build unix

package bootcheck

import (
	"os"
	"strconv"
)

// chownIfSudo changes ownership of path to SUDO_UID:SUDO_GID when running
// under sudo so checked-in bootcheck JSON files remain owned by the invoking
// user rather than root.
func chownIfSudo(path string) {
	if os.Geteuid() != 0 {
		return
	}
	uidStr, gidStr := os.Getenv("SUDO_UID"), os.Getenv("SUDO_GID")
	if uidStr == "" || gidStr == "" {
		return
	}
	uid, err1 := strconv.Atoi(uidStr)
	gid, err2 := strconv.Atoi(gidStr)
	if err1 != nil || err2 != nil {
		return
	}
	_ = os.Chown(path, uid, gid)
}
