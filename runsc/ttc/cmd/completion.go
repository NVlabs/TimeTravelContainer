// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

var topLevelCompletionCommands = []string{
	"attach", "checkpoint", "commit", "completion", "container", "cp", "create", "daemon", "dehydrate",
	"diff", "events", "exec", "fork", "help", "image", "images", "inspect", "kill", "load", "logs",
	"ls", "migrate", "node", "pause", "port", "ps", "pull", "rehydrate", "rename", "restart",
	"restore", "resume", "rm", "rmi", "run", "save", "start", "stats", "stop", "tag", "top", "tty",
	"unpause", "volume", "wait",
}

const bashCompletion = `# bash completion for ttc
_ttc_completion() {
  local current i
  local -a before globals
  current="${COMP_WORDS[COMP_CWORD]}"
  before=()
  globals=()
  for ((i=1; i<COMP_CWORD; i++)); do
    before+=("${COMP_WORDS[i]}")
  done
  for ((i=0; i<${#before[@]}; i++)); do
    case "${before[i]}" in
      --daemon-socket)
        globals+=("${before[i]}")
        if ((i+1 < ${#before[@]})); then
          globals+=("${before[i+1]}")
          ((i++))
        else
          break
        fi
        ;;
      --daemon-socket=*|--unsafe-no-host-isolation)
        globals+=("${before[i]}")
        ;;
      *) break ;;
    esac
  done
  mapfile -t COMPREPLY < <(command ttc "${globals[@]}" _complete "${before[@]}" "$current")
}
complete -F _ttc_completion ttc
`

const zshCompletion = `#compdef ttc
_ttc_completion() {
  local -a before candidates globals
  local i
  before=()
  globals=()
  for ((i=2; i<CURRENT; i++)); do
    before+=("${words[i]}")
  done
  for ((i=1; i<=${#before[@]}; i++)); do
    case "${before[i]}" in
      --daemon-socket)
        globals+=("${before[i]}")
        if ((i < ${#before[@]})); then
          ((i++))
          globals+=("${before[i]}")
        else
          break
        fi
        ;;
      --daemon-socket=*|--unsafe-no-host-isolation)
        globals+=("${before[i]}")
        ;;
      *) break ;;
    esac
  done
  candidates=("${(@f)$(command ttc "${globals[@]}" _complete "${before[@]}" "${words[CURRENT]}")}")
  compadd -- "${candidates[@]}"
}
compdef _ttc_completion ttc
`

const fishCompletion = `function __ttc_completion
    set -l before (commandline -opc)
    if test (count $before) -gt 0
        set -e before[1]
    end
    set -l globals
    set -l scan $before
    while test (count $scan) -gt 0
        switch $scan[1]
            case --daemon-socket
                if test (count $scan) -lt 2
                    break
                end
                set -a globals $scan[1] $scan[2]
                set -e scan[1..2]
            case "--daemon-socket=*" --unsafe-no-host-isolation
                set -a globals $scan[1]
                set -e scan[1]
            case "*"
                break
        end
    end
    command ttc $globals _complete $before (commandline -ct)
end
complete -c ttc -f -a "(__ttc_completion)"
`

func runCompletion(args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: ttc completion bash|zsh|fish")
	}
	switch args[0] {
	case "bash":
		_, _ = io.WriteString(stdout, bashCompletion)
	case "zsh":
		_, _ = io.WriteString(stdout, zshCompletion)
	case "fish":
		_, _ = io.WriteString(stdout, fishCompletion)
	default:
		return fmt.Errorf("unsupported completion shell %q; supported shells are bash, zsh, and fish", args[0])
	}
	return nil
}

func runDynamicCompletion(args []string, stdout io.Writer, backend backend) error {
	prefix := ""
	words := args
	if len(args) != 0 {
		prefix = args[len(args)-1]
		words = args[:len(args)-1]
	}
	candidates, err := completionCandidates(stripGlobalCompletionOptions(words), backend)
	if err != nil {
		// Completion must remain unobtrusive when runtime or image state is
		// temporarily unavailable.
		return nil
	}
	seen := make(map[string]struct{}, len(candidates))
	sort.Strings(candidates)
	for _, candidate := range candidates {
		if !strings.HasPrefix(candidate, prefix) {
			continue
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		fmt.Fprintln(stdout, candidate)
	}
	return nil
}

func stripGlobalCompletionOptions(words []string) []string {
	for len(words) != 0 {
		word := words[0]
		switch {
		case word == "--unsafe-no-host-isolation":
			words = words[1:]
		case word == "--daemon-socket":
			if len(words) == 1 {
				return nil
			}
			words = words[2:]
		case strings.HasPrefix(word, "--daemon-socket="):
			words = words[1:]
		default:
			return words
		}
	}
	return nil
}

func completionCandidates(words []string, backend backend) ([]string, error) {
	if len(words) == 0 {
		return append([]string(nil), topLevelCompletionCommands...), nil
	}
	command := words[0]
	rest := words[1:]
	if command == "unpause" {
		command = "resume"
	}
	if command == "container" {
		if len(rest) == 0 {
			return []string{"attach", "create", "exec", "inspect", "kill", "logs", "ls", "pause", "restart", "rm", "run", "start", "stop", "top", "unpause", "wait"}, nil
		}
		command = rest[0]
		if command == "unpause" {
			command = "resume"
		}
		rest = rest[1:]
	}
	switch command {
	case "daemon":
		if len(rest) == 0 {
			return []string{"request", "requests", "start", "status", "stop"}, nil
		}
		if rest[0] == "start" && len(rest) == 1 {
			return []string{"--advertise", "--control-only", "--cpu-features", "--cpu-profile", "--cpu-topology", "--experimental-no-cpuid-faulting", "--listen", "--memory-target", "--node", "--platform", "--unsafe-access-host-group", "--unsafe-no-host-isolation"}, nil
		}
		if rest[0] == "start" && len(rest) == 2 && rest[1] == "--platform" {
			return runtimePlatformCompletions(), nil
		}
		if rest[0] == "request" && len(rest) == 1 {
			return []string{"inspect", "resolve"}, nil
		}
		return nil, nil
	case "image":
		if len(rest) == 0 {
			return []string{"inspect", "load", "ls", "pull", "rm", "save", "tag"}, nil
		}
		if rest[0] == "inspect" || rest[0] == "rm" || rest[0] == "remove" || rest[0] == "save" || rest[0] == "tag" {
			return imageCompletionCandidates(backend)
		}
		return nil, nil
	case "save":
		return imageCompletionCandidates(backend)
	case "port":
		if len(rest) == 0 {
			return []string{"ls", "publish", "unpublish"}, nil
		}
		if rest[0] == "ls" || rest[0] == "publish" || rest[0] == "unpublish" {
			return familyCompletionCandidates(backend, true, true)
		}
		return nil, nil
	case "node":
		if len(rest) == 0 {
			return []string{"ls", "rebalance", "rm", "stop"}, nil
		}
		if rest[0] == "rm" || rest[0] == "stop" || rest[0] == "rebalance" {
			return nodeCompletionCandidates(backend)
		}
		return nil, nil
	case "exec":
		return execCompletionCandidates(rest, backend)
	case "pull", "run", "create":
		return imageCompletionCandidates(backend)
	case "rmi", "tag":
		return imageCompletionCandidates(backend)
	case "inspect":
		candidates, err := familyCompletionCandidates(backend, false, true)
		if err != nil || words[0] == "container" {
			return candidates, err
		}
		// An inspect of no type finds images and volumes too.
		images, err := imageCompletionCandidates(backend)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, images...)
		if volumes, ok := backend.(volumeCommandBackend); ok {
			list, err := volumes.listVolumes()
			if err != nil {
				return nil, err
			}
			for _, volume := range list {
				candidates = append(candidates, volume.Name)
			}
		}
		return candidates, nil
	case "start", "restart", "attach", "logs", "pause", "resume", "rehydrate", "kill", "wait", "top", "diff":
		return familyCompletionCandidates(backend, true, true)
	case "rm":
		candidates, err := familyAndBranchCompletionCandidates(backend)
		return append(candidates, "-f", "--force"), err
	case "dehydrate", "stop":
		return familyAndBranchCompletionCandidates(backend)
	case "cp":
		return familyCompletionCandidates(backend, true, true)
	case "fork":
		return familyCompletionCandidates(backend, true, true)
	default:
		return nil, nil
	}
}

func nodeCompletionCandidates(backend backend) ([]string, error) {
	nodes, ok := backend.(elasticNodeBackend)
	if !ok {
		return nil, nil
	}
	records, err := nodes.clusterNodes()
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(records))
	for _, record := range records {
		result = append(result, record.NodeID)
	}
	return result, nil
}

func familyAndBranchCompletionCandidates(backend backend) ([]string, error) {
	families, err := backend.listFamilies()
	if err != nil {
		return nil, err
	}
	var candidates []string
	for _, family := range families {
		name := familyDisplayName(family)
		candidates = append(candidates, name)
		for _, branch := range family.Branches {
			candidates = append(candidates, name+"@"+branch.ID)
		}
	}
	return candidates, nil
}

func familyCompletionCandidates(backend backend, branches, includeMain bool) ([]string, error) {
	families, err := backend.listFamilies()
	if err != nil {
		return nil, err
	}
	var candidates []string
	for _, family := range families {
		name := familyDisplayName(family)
		if !branches {
			candidates = append(candidates, name)
			continue
		}
		for _, branch := range family.Branches {
			if !includeMain && branch.ID == defaultBranchID {
				continue
			}
			candidates = append(candidates, name+"@"+branch.ID)
		}
	}
	return candidates, nil
}

func imageCompletionCandidates(backend backend) ([]string, error) {
	images, err := backend.listImages()
	if err != nil {
		return nil, err
	}
	candidates := make([]string, 0, 2*len(images))
	for _, image := range images {
		candidates = append(candidates, image.Reference)
		if image.Digest != "" {
			candidates = append(candidates, image.Digest)
		}
	}
	return candidates, nil
}

func execCompletionCandidates(rest []string, backend backend) ([]string, error) {
	if len(rest) == 0 {
		targets, err := familyCompletionCandidates(backend, true, true)
		return append([]string{"kill", "ls", "wait"}, targets...), err
	}
	switch rest[0] {
	case "ls":
		return familyCompletionCandidates(backend, true, true)
	case "wait", "kill":
		if len(rest) == 1 {
			return familyCompletionCandidates(backend, true, true)
		}
		if len(rest) == 2 {
			target, err := parseSelector(rest[1])
			if err != nil {
				return nil, nil
			}
			sessions, err := backend.execSessions(target)
			if err != nil {
				return nil, err
			}
			candidates := make([]string, 0, len(sessions))
			for _, session := range sessions {
				candidates = append(candidates, session.ID)
			}
			return candidates, nil
		}
		return nil, nil
	default:
		return familyCompletionCandidates(backend, true, true)
	}
}
