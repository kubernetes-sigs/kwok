#!/usr/bin/env bash
# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Runs the benchmark e2e cases on the base revision and on the current revision,
# one after the other on the same machine, and fails when a step of the current
# revision is slower than the base by more than the limits of its case.

DIR="$(dirname "${BASH_SOURCE[0]}")"

ROOT_DIR="$(realpath "${DIR}/..")"

BASE_REF="HEAD^1"
PAIRS=3
OUT_DIR="${ROOT_DIR}/benchmark-results"
# The cases are given as arguments, each one as <case>[:<best>:<worst>].
CASES=()

function usage() {
  echo "Usage: ${0} [--base-ref <ref>] [--pairs <n>] [--out <dir>] <case>[:<best>:<worst>]... [--help]"
  echo "  --base-ref <ref> is the base revision (default ${BASE_REF})"
  echo "  --pairs <n> is how many runs of the base and of the current revision (default ${PAIRS}), the order alternates"
  echo "  --out <dir> is the directory of the result files (default ${OUT_DIR})"
  echo "  <case> is an e2e case, for example e2e/kwokctl/benchmark, and at least one is required"
  echo "  <best> is how many times slower than the fastest base run the fastest run can be (default of hack/benchmark_compare)"
  echo "  <worst> is how many times slower than the slowest base run the slowest run can be (default of hack/benchmark_compare)"
}

# add_case adds a case given as <case>[:<best>:<worst>]. The Go tool checks the limits,
# so a wrong limit fails here and not after the runs.
function add_case() {
  local spec="${1}"
  local case_path best worst extra other

  IFS=: read -r case_path best worst extra <<<"${spec}"
  if [[ -z "${case_path}" ]]; then
    echo "Error: ${spec} has no case"
    usage
    exit 1
  fi
  if [[ "${spec}" != "${case_path}" ]]; then
    if [[ "${spec//[^:]/}" != "::" ]] || [[ -z "${worst}" ]] || ! (cd "${ROOT_DIR}" && go run ./hack/benchmark_compare --check --best "${best}" --worst "${worst}") >&2; then
      echo "Error: ${spec} is not <case>:<best>:<worst>"
      usage
      exit 1
    fi
  fi
  for other in "${CASES[@]}"; do
    if [[ "$(basename "${other%%:*}")" == "$(basename "${case_path}")" ]]; then
      echo "Error: the case $(basename "${case_path}") is given twice"
      exit 1
    fi
  done
  CASES+=("${spec}")
}

function args() {
  while [[ $# -gt 0 ]]; do
    arg="$1"
    case ${arg} in
    --help)
      usage
      exit 0
      ;;
    --base-ref | --base-ref=*)
      [[ "${arg#*=}" != "${arg}" ]] && BASE_REF="${arg#*=}" || { BASE_REF="${2}" && shift; } || :
      shift
      ;;
    --pairs | --pairs=*)
      [[ "${arg#*=}" != "${arg}" ]] && PAIRS="${arg#*=}" || { PAIRS="${2}" && shift; } || :
      shift
      ;;
    --out | --out=*)
      [[ "${arg#*=}" != "${arg}" ]] && OUT_DIR="${arg#*=}" || { OUT_DIR="${2}" && shift; } || :
      shift
      ;;
    -*)
      echo "Error: Unknown argument: ${arg}"
      usage
      exit 1
      ;;
    *)
      add_case "${arg}"
      shift
      ;;
    esac
  done
  if [[ "${#CASES[@]}" == 0 ]]; then
    echo "Error: at least one case is required"
    usage
    exit 1
  fi
  if ! [[ "${PAIRS}" =~ ^[1-9][0-9]*$ ]]; then
    echo "Error: --pairs must be a number over zero"
    usage
    exit 1
  fi
}

# build_binaries builds kwok and kwokctl in the tree and prints the directory of the binaries.
function build_binaries() {
  local tree="${1}"
  local platform
  platform="$(go env GOOS)/$(go env GOARCH)"
  rm -f "${tree}/bin/${platform}/kwok" "${tree}/bin/${platform}/kwokctl"
  (cd "${tree}" && ./hack/releases.sh --bin kwok --bin kwokctl --platform "${platform}") >&2 || return 1
  [[ -x "${tree}/bin/${platform}/kwok" && -x "${tree}/bin/${platform}/kwokctl" ]] || return 1
  echo "${tree}/bin/${platform}"
}

# run_case runs a case with the binaries of a revision and appends its results to a file.
function run_case() {
  local case_path="${1}"
  local bin_dir="${2}"
  local result="${3}"
  echo "Running ${case_path} with the binaries in ${bin_dir}, results in ${result}"
  (cd "${ROOT_DIR}" && KWOK_E2E_BIN_DIR="${bin_dir}" BENCHMARK_RESULT="${result}" ./hack/e2e-test.sh "${case_path}")
}

BASE_TREE=""

# warn prints a warning that GitHub shows as an annotation, and adds it to the summary of the job.
function warn() {
  echo "::warning::${1}"
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
    echo "Warning: ${1}" >>"${GITHUB_STEP_SUMMARY}"
  fi
}

# has_commit tells if the revision is a commit of the repository.
function has_commit() {
  git -C "${ROOT_DIR}" rev-parse --verify --quiet "${1}^{commit}" >/dev/null
}

# resolve_base_ref makes the base revision available. The commit before a push can be missing, because
# the push is the first one of a branch (all zeros) or replaced its old commits, so then the parent
# of the current commit is used and the warning says that it is another comparison.
function resolve_base_ref() {
  if ! [[ "${BASE_REF}" =~ ^0+$ ]] && ! has_commit "${BASE_REF}"; then
    git -C "${ROOT_DIR}" fetch --no-tags --depth=1 origin "${BASE_REF}" >/dev/null 2>&1 || :
  fi
  if ! has_commit "${BASE_REF}" && [[ "${BASE_REF}" != "HEAD^1" ]]; then
    warn "The base revision ${BASE_REF} is not available, so the benchmark is compared with HEAD^1 and not with the commits of the push"
    BASE_REF="HEAD^1"
  fi
}

function cleanup() {
  if [[ -n "${BASE_TREE}" ]]; then
    git -C "${ROOT_DIR}" worktree remove --force "${BASE_TREE}"
    rm -rf "$(dirname "${BASE_TREE}")"
  fi
}

# compare prints the comparison of a case and returns its status.
function compare() {
  local name="${1}"
  local best="${2}"
  local worst="${3}"
  shift 3
  local summary="${OUT_DIR}/${name}.md"
  local status=0
  local limit_args=()
  if [[ -n "${best}" ]]; then
    limit_args=(--best "${best}" --worst "${worst}")
  fi
  (cd "${ROOT_DIR}" && go run ./hack/benchmark_compare --name "${name}" "${limit_args[@]}" "$@") >"${summary}" || status=1
  cat "${summary}"
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
    cat "${summary}" >>"${GITHUB_STEP_SUMMARY}"
  fi
  return "${status}"
}

function main() {
  local pr_bin_dir
  local base_bin_dir=""
  local spec
  local case_path
  local best
  local worst
  local order
  local side
  local failed_pairs
  local base_status
  local pr_status
  local name
  local i
  local base_result
  local pr_result
  local pair_args
  local failed=0

  # The tests run in their own directory, so the result files need an absolute path.
  mkdir -p "${OUT_DIR}"
  OUT_DIR="$(realpath "${OUT_DIR}")"

  pr_bin_dir="$(build_binaries "${ROOT_DIR}")" || exit 1

  # A benchmark that cannot be compared with the base must not pass, so a missing or broken base fails.
  resolve_base_ref
  if ! has_commit "${BASE_REF}"; then
    echo "Error: The base revision ${BASE_REF} does not exist, so the benchmark cannot be compared"
    exit 1
  fi
  BASE_TREE="$(mktemp -d)/base"
  trap cleanup EXIT
  git -C "${ROOT_DIR}" worktree add --detach "${BASE_TREE}" "${BASE_REF}" >&2 || exit 1
  if ! base_bin_dir="$(build_binaries "${BASE_TREE}")"; then
    echo "Error: The base revision ${BASE_REF} does not build, so the benchmark cannot be compared"
    exit 1
  fi

  for spec in "${CASES[@]}"; do
    IFS=: read -r case_path best worst _ <<<"${spec}"
    name="$(basename "${case_path}")"
    rm -f "${OUT_DIR}/${name}".*

    pair_args=()
    failed_pairs=0
    for i in $(seq 1 "${PAIRS}"); do
      base_result="${OUT_DIR}/${name}.${i}.base.json"
      pr_result="${OUT_DIR}/${name}.${i}.pr.json"
      pair_args+=("${base_result}" "${pr_result}")
      # The failed steps are in the results. A run that fails without one, for example when it cannot
      # destroy its cluster, fails the case only if the other side of the pair did not fail.
      order=(base pr)
      if ((i % 2 == 0)); then
        order=(pr base)
      fi
      base_status=0
      pr_status=0
      for side in "${order[@]}"; do
        if [[ "${side}" == base ]]; then
          run_case "${case_path}" "${base_bin_dir}" "${base_result}" || base_status=$?
        else
          run_case "${case_path}" "${pr_bin_dir}" "${pr_result}" || pr_status=$?
        fi
      done
      if [[ "${pr_status}" != 0 && "${base_status}" == 0 ]]; then
        echo "Error: The run ${i} of ${name} with the current revision failed and the one with the base did not"
        failed=1
      fi
      if [[ "${pr_status}" != 0 && "${base_status}" != 0 ]]; then
        failed_pairs=$((failed_pairs + 1))
      fi
    done
    if ((failed_pairs == PAIRS)); then
      echo "Error: Every run of ${name} failed, so nothing was compared"
      failed=1
    fi
    compare "${name}" "${best}" "${worst}" "${pair_args[@]}" || failed=1
  done

  if [[ "${failed}" != 0 ]]; then
    echo "Error: The benchmark failed or a step is slower than the limit"
    exit 1
  fi
}

args "$@"

main
