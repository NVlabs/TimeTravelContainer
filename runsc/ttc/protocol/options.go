// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"strconv"
	"strings"
)

// The short boolean options of a command that one dash may join, as run's
// -dit joins -d, -i and -t: ttcd expands its commands' clusters of these
// alone, and ttc and ttcd read the options of a command they classify, as
// whether a run detaches, with the same.
const (
	RunShortBools    = "dit"
	CreateShortBools = "it"
	StartShortBools  = "ai"
	ExecShortBools   = "dit"
	PsShortBools     = "aqls"
)

// RunValueOptions are the options of run and create that take a value as the
// next argument: ttcd's, and --node, which ttcd's daemon takes as the
// container's placement before ttcd parses the rest. ttc, which reads a run's
// --env-file and --label-file and resolves its -e NAME, ttcd's daemon, which
// places the run and publishes its ports, and ttcd find the run's options
// before its image, its first operand, past these. Lists of their own fell
// behind ttcd's options: one missed --gfx-fork, which took its value for the
// image and left the run's later options to the guest's command.
var RunValueOptions = []string{
	"--name", "--pull", "--workdir", "-w", "--user", "-u", "--hostname",
	"-h", "--network", "--net", "--ip", "--mac-address", "--interface-name",
	"--publish", "-p", "--add-host", "--dns", "--dns-search",
	"--dns-option", "--dns-opt", "--entrypoint", "--stop-signal",
	"--stop-timeout", "--pids-limit", "--memory", "-m", "--memory-swap",
	"--cpus", "--cpu-shares", "--cpu-period", "--cpu-quota", "--shm-size",
	"--group-add", "--cap-add", "--cap-drop", "--ulimit", "--env", "-e",
	"--env-file", "--label", "-l", "--label-file", "--volume", "-v",
	"--mount", "--tmpfs", "--log-driver", "--log-opt", "--gfx-fork",
	"--nvproxy-fork", "--attach", "-a", "--node",
}

// ExecValueOptions are the options of exec that take a value as the next
// argument, as RunValueOptions are run's.
var ExecValueOptions = []string{
	"--workdir", "-w", "--user", "-u", "--env", "-e", "--env-file",
	"--additional-gids", "--cap", "--process", "--session",
}

var (
	runValueOptions  = optionNames(RunValueOptions)
	execValueOptions = optionNames(ExecValueOptions)
)

func optionNames(options []string) map[string]bool {
	names := make(map[string]bool, len(options))
	for _, option := range options {
		names[strings.TrimLeft(option, "-")] = true
	}
	return names
}

// RunOptionTakesValue reports whether arg, an option of run or create with no
// inline value, takes the next argument as its value. As Go's flag package,
// which ttcd parses the options with, it takes an option with one dash or two
// alike.
func RunOptionTakesValue(arg string) bool {
	return optionTakesValue(runValueOptions, arg)
}

// ExecOptionTakesValue is RunOptionTakesValue of exec's options.
func ExecOptionTakesValue(arg string) bool {
	return optionTakesValue(execValueOptions, arg)
}

// RunOptions returns the options that a run's or a create's arguments start
// with, those before its image, its first operand. The arguments after the
// image are the guest's command's, none of the run's, though ls's -d looks
// like run's.
func RunOptions(args []string) []string {
	return leadingOptions(args, RunOptionTakesValue)
}

// ExecOptions is RunOptions of exec's arguments, whose first operand is its
// container.
func ExecOptions(args []string) []string {
	return leadingOptions(args, ExecOptionTakesValue)
}

// BoolOption reports whether options, a command's, set its boolean option
// of the short name short and the long name long, such as 'd' and "detach",
// as ttcd's parsing of them does: either name after one dash or two, as Go's
// flag package takes it, with a value after "=" or none, or the short name
// in a cluster of the short options in cluster, the command's, as ttcd takes
// run's -dit. The last that sets it counts, and options end at "--".
func BoolOption(options []string, short byte, long, cluster string) bool {
	value := false
	for _, arg := range options {
		if arg == "--" {
			break
		}
		name, ok := strings.CutPrefix(arg, "-")
		if !ok {
			continue
		}
		double := strings.HasPrefix(name, "-")
		name, setting, valued := strings.Cut(strings.TrimPrefix(name, "-"), "=")
		switch {
		case name == long || name == string(short):
			if !valued {
				value = true
			} else if parsed, err := strconv.ParseBool(setting); err == nil {
				value = parsed
			}
		case !double && !valued && strings.IndexByte(name, short) >= 0 && strings.Trim(name, cluster) == "":
			value = true
		}
	}
	return value
}

// RunDetaches reports whether a run's arguments, past "run", set -d.
func RunDetaches(args []string) bool {
	return BoolOption(RunOptions(args), 'd', "detach", RunShortBools)
}

// StartAttaches reports whether a start's arguments, past "start", set -a.
func StartAttaches(args []string) bool {
	return BoolOption(args, 'a', "attach", StartShortBools)
}

// Interactive reports whether the arguments of command, an attach, a start,
// a run or an exec, past its name, set -i, which forwards the client's stdin
// to the guest.
func Interactive(command string, args []string) bool {
	switch command {
	case "attach":
		return BoolOption(args, 'i', "interactive", "")
	case "start":
		return BoolOption(args, 'i', "interactive", StartShortBools)
	case "run":
		return BoolOption(RunOptions(args), 'i', "interactive", RunShortBools)
	case "exec":
		return BoolOption(ExecOptions(args), 'i', "interactive", ExecShortBools)
	default:
		return false
	}
}

// leadingOptions returns the options that args start with, which end where
// Go's flag package ends them: at the first operand, or at "--".
func leadingOptions(args []string, takesValue func(string) bool) []string {
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--" || arg == "-" || !strings.HasPrefix(arg, "-"):
			return args[:i]
		case takesValue(arg):
			i++
		}
	}
	return args
}

func optionTakesValue(names map[string]bool, arg string) bool {
	name, ok := strings.CutPrefix(arg, "-")
	if !ok {
		return false
	}
	return names[strings.TrimPrefix(name, "-")]
}
