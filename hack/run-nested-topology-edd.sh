#!/usr/bin/env bash
# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0

# Scores KAI Scheduler on the 200 nested-topology ground-truth cases: each case runs one scheduling
# cycle through the real cache and snapshot, backed by in-memory fake clientsets.
# Extra arguments go to the runner, e.g. --verbose, --cases nt-001,nt-151, --json results.json.
set -euo pipefail

cd "$(dirname "$0")/.."
exec go run ./cmd/nested-topology-edd "$@"
