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
# revision is slower than the base by more than a ratio.

DIR="$(dirname "${BASH_SOURCE[0]}")"

ROOT_DIR="$(realpath "${DIR}/..")"

BASE_REF="HEAD^1"
RATIO=""
PAIRS=2
OUT_DIR="${ROOT_DIR}/benchmark-results"
CASES=()

function usage() {
  echo "Usage: ${0} [--base-ref <ref>] [--ratio <ratio>] [--pairs <n>] [--out <dir>] [cases...] [--help]"
  echo "  --base-ref <ref> is the base revision (default ${BASE_REF})"
  echo "  --ratio <ratio> is how many times slower than the base a step can be (default is the one of hack/benchmark_compare)"
  echo "  --pairs <n> is how many runs of the base and of the current revision (default ${PAIRS}), the order alternates"
  echo "  --out <dir> is the directory of the result files (default ${OUT_DIR})"
  echo "  cases are the e2e cases (default e2e/kwokctl/benchmark and e2e/kwokctl/benchmark-hack)"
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
    --ratio | --ratio=*)
      [[ "${arg#*=}" != "${arg}" ]] && RATIO="${arg#*=}" || { RATIO="${2}" && shift; } || :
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
      CASES+=("${arg}")
      shift
      ;;
    esac
  done
  if [[ "${#CASES[@]}" == 0 ]]; then
    CASES=(e2e/kwokctl/benchmark e2e/kwokctl/benchmark-hack)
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

function cleanup() {
  if [[ -n "${BASE_TREE}" ]]; then
    git -C "${ROOT_DIR}" worktree remove --force "${BASE_TREE}"
  fi
}

# compare prints the comparison of a case and returns its status.
function compare() {
  local name="${1}"
  shift
  local summary="${OUT_DIR}/${name}.md"
  local status=0
  local ratio_args=()
  if [[ -n "${RATIO}" ]]; then
    ratio_args=(--ratio "${RATIO}")
  fi
  (cd "${ROOT_DIR}" && go run ./hack/benchmark_compare --name "${name}" "${ratio_args[@]}" "$@") >"${summary}" || status=1
  cat "${summary}"
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
    cat "${summary}" >>"${GITHUB_STEP_SUMMARY}"
  fi
  return "${status}"
}

function main() {
  local pr_bin_dir
  local base_bin_dir=""
  local case_path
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

  if git -C "${ROOT_DIR}" rev-parse --verify --quiet "${BASE_REF}^{commit}" >/dev/null; then
    BASE_TREE="$(mktemp -d)/base"
    trap cleanup EXIT
    git -C "${ROOT_DIR}" worktree add --detach "${BASE_TREE}" "${BASE_REF}" >&2 || exit 1
    if ! base_bin_dir="$(build_binaries "${BASE_TREE}")"; then
      warn "The base revision ${BASE_REF} does not build, so the benchmark is not compared"
      base_bin_dir=""
    fi
  else
    warn "The base revision ${BASE_REF} does not exist, so the benchmark is not compared"
  fi

  for case_path in "${CASES[@]}"; do
    name="$(basename "${case_path}")"
    rm -f "${OUT_DIR}/${name}".*

    if [[ -z "${base_bin_dir}" ]]; then
      run_case "${case_path}" "${pr_bin_dir}" "${OUT_DIR}/${name}.pr.json" || failed=1
      continue
    fi

    pair_args=()
    for i in $(seq 1 "${PAIRS}"); do
      base_result="${OUT_DIR}/${name}.${i}.base.json"
      pr_result="${OUT_DIR}/${name}.${i}.pr.json"
      pair_args+=("${base_result}" "${pr_result}")
      # The failed steps are in the results, so the status of a run is not used.
      if ((i % 2 == 1)); then
        run_case "${case_path}" "${base_bin_dir}" "${base_result}" || :
        run_case "${case_path}" "${pr_bin_dir}" "${pr_result}" || :
      else
        run_case "${case_path}" "${pr_bin_dir}" "${pr_result}" || :
        run_case "${case_path}" "${base_bin_dir}" "${base_result}" || :
      fi
    done
    compare "${name}" "${pair_args[@]}" || failed=1
  done

  if [[ "${failed}" != 0 ]]; then
    echo "Error: The benchmark failed or a step is slower than the limit"
    exit 1
  fi
}

args "$@"

main
