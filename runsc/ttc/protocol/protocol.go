// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package protocol contains the intentionally tiny TTC client/daemon wire
// contract shared by the thin client and the full daemon implementation.
package protocol

import (
	"errors"
	"io"
	"strings"
	"syscall"
	"time"
)

// DaemonAPIVersion is the exact version of ttcd's API, which every request
// names and ttcd requires. The client, ttc, also requires an exact build match:
// the API is private to the two, which a release ships together.
const DaemonAPIVersion = 10

// CopyPreparedInput says of a cp from '-' that its standard input is the
// archive of a host path, as ttc and ttcd write one, rather than a tar stream
// of the user's: the copy then names what it copies as a cp of the path would.
const CopyPreparedInput = "--ttc-prepared-input"

// CopySparseOutput says of a cp to '-' that ttc or ttcd unpacks its archive,
// rather than any tar of the user's: a file with holes may then go as a
// sparse member, in GNU's PAX format 1.0, which holds its data alone.
const CopySparseOutput = "--ttc-sparse-output"

// StaleRouteRefusal begins a node's answer to a command routed to it by a
// placement that another command has changed since: it moved the command's
// branch, unplaced it, or claims it. The node refuses before it runs or
// journals the command, which may therefore go again under its request ID.
const StaleRouteRefusal = "ttcd: stale routed command:"

// StaleRouteWait bounds how long a client, or a node that routed a command,
// sends the command again while nodes refuse it as routed stale.
const StaleRouteWait = time.Minute

// StaleRouteAnswer reports whether stderr, all that a command's answer wrote
// there, is a node's refusal of a stale route and nothing else.
func StaleRouteAnswer(stderr string) bool {
	return strings.HasPrefix(stderr, StaleRouteRefusal) && strings.Count(stderr, "\n") == 1 && strings.HasSuffix(stderr, "\n")
}

// ConnectionLost reports whether err is that of a connection to ttcd that
// ttcd's end closed or reset before it answered, as its exit does: ttcd
// killed but not yet gone still accepts connections, which its exit resets.
func ConnectionLost(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// CommandUsesTerminalControl reports whether a CLI command can ask the client
// for terminal mode or size updates. This is part of the wire contract rather
// than a client implementation detail: every daemon relay must keep the
// request stream open for these commands even when guest stdin is detached.
// Keeping the classifier here prevents the lightweight client and ttcd's
// internal client from silently drifting apart.
func CommandUsesTerminalControl(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == "container" {
		args = args[1:]
		if len(args) == 0 {
			return false
		}
	}
	switch args[0] {
	case "attach":
		// Whether the selected console is a TTY is known only by ttcd.
		return true
	case "start":
		return StartAttaches(args[1:])
	case "run":
		return BoolOption(RunOptions(args[1:]), 't', "tty", RunShortBools)
	case "exec":
		if len(args) > 1 && (args[1] == "ls" || args[1] == "wait" || args[1] == "kill") {
			return false
		}
		return BoolOption(ExecOptions(args[1:]), 't', "tty", ExecShortBools)
	default:
		return false
	}
}
