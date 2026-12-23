// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package specutils

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	mobyuser "github.com/moby/sys/user"
)

// maxUserID is the largest user or group ID a container's process can have.
const maxUserID = 1<<31 - 1

// ExecUser is the user, group and supplementary groups a container's process
// runs with.
type ExecUser struct {
	UID            uint32
	GID            uint32
	AdditionalGIDs []uint32
}

// ResolveExecUser resolves, as Docker does, the user a container's process runs
// as: user, a user name or UID optionally followed by ":" and a group name or
// GID, in the container's /etc/passwd and /etc/group, and groupAdd, group names
// or GIDs, in its /etc/group. A UID or GID that no entry has stands for itself;
// a name that none has is an error. The supplementary groups are the process's
// group, then, unless user names a group, the groups that list the user as a
// member, then groupAdd's, each once. open opens the container's file name; it
// returns a nil reader, and no error, if there is no such file.
// ResolveExecUser closes the readers that open returns.
func ResolveExecUser(user string, groupAdd []string, open func(name string) (io.ReadCloser, error)) (ExecUser, error) {
	resolved, err := resolveUser(user, open)
	if err != nil {
		return ExecUser{}, fmt.Errorf("resolving user %q: %w", user, err)
	}
	result := ExecUser{UID: uint32(resolved.Uid), GID: uint32(resolved.Gid)}
	seen := make(map[uint32]struct{}, 1+len(resolved.Sgids)+len(groupAdd))
	add := func(gid uint32) {
		if _, ok := seen[gid]; !ok {
			seen[gid] = struct{}{}
			result.AdditionalGIDs = append(result.AdditionalGIDs, gid)
		}
	}
	// Docker makes the process's group a supplementary group too, so that a
	// process that changes its group stays in it (CVE-2022-36109).
	add(result.GID)
	for _, gid := range resolved.Sgids {
		add(uint32(gid))
	}
	for _, group := range groupAdd {
		gids, err := resolveAdditionalGroup(group, open)
		if err != nil {
			return ExecUser{}, fmt.Errorf("resolving additional group %q: %w", group, err)
		}
		for _, gid := range gids {
			add(uint32(gid))
		}
	}
	return result, nil
}

func resolveUser(user string, open func(name string) (io.ReadCloser, error)) (*mobyuser.ExecUser, error) {
	if err := validateUserSpecNumericIDs(user); err != nil {
		return nil, err
	}
	passwd, err := open("/etc/passwd")
	if err != nil {
		return nil, err
	}
	defer closeAccounts(passwd)
	group, err := open("/etc/group")
	if err != nil {
		return nil, err
	}
	defer closeAccounts(group)
	return mobyuser.GetExecUser(user, &mobyuser.ExecUser{}, passwd, group)
}

// resolveAdditionalGroup resolves one group of groupAdd. mobyuser resolves a
// list of them in a map's order.
func resolveAdditionalGroup(group string, open func(name string) (io.ReadCloser, error)) ([]int, error) {
	if err := validateNumericID(group, "additional group ID"); err != nil {
		return nil, err
	}
	accounts, err := open("/etc/group")
	if err != nil {
		return nil, err
	}
	defer closeAccounts(accounts)
	return mobyuser.GetAdditionalGroups([]string{group}, accounts)
}

func closeAccounts(reader io.ReadCloser) {
	if reader != nil {
		reader.Close()
	}
}

// validateNumericID rejects syntactically numeric IDs that cannot be
// represented by the user package. Without this check, strconv.Atoi overflow
// in mobyuser.GetExecUser causes an all-decimal user or group argument to be
// treated as a name and looked up in the image's passwd or group file.
func validateNumericID(value, kind string) error {
	if value == "" || !isDecimalInteger(value) {
		return nil
	}
	id, err := strconv.ParseInt(value, 10, 32)
	if err != nil || id < 0 || id > maxUserID {
		return fmt.Errorf("numeric %s %q must be in range 0-%d", kind, value, maxUserID)
	}
	return nil
}

func isDecimalInteger(value string) bool {
	if value == "" {
		return false
	}
	firstDigit := 0
	if value[0] == '+' || value[0] == '-' {
		firstDigit = 1
	}
	if firstDigit == len(value) {
		return false
	}
	for i := firstDigit; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func validateUserSpecNumericIDs(userSpec string) error {
	user, group, _ := strings.Cut(userSpec, ":")
	if err := validateNumericID(user, "user ID"); err != nil {
		return err
	}
	if err := validateNumericID(group, "group ID"); err != nil {
		return err
	}
	return nil
}
