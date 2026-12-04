#!/usr/bin/env bash
# Shared helpers for the attribute-map integration tests.
# Each test's run.sh sources this file:
#   source "$(dirname "$0")/../lib/common.sh"
#
# Layout of the CodePipeline "Tests" artifact (CODEBUILD_SRC_DIR):
#   ssosync                       the binary under test
#   deploy/                       stack.yml + parameter files
#   tests/attribute_map/          these tests (import.py, export.py, baseline/, maps/, lib/, <test>/)
#
# Environment (set by each test's buildspec.yml):
#   SCIMEndpointUrl, SCIMAccessToken, GoogleCustomerId,
#   GoogleImpersonateServiceAccount   CLI tests only (from Secrets Manager); the
#                     CLI runs keyless (Workload Identity Federation), see
#                     tests/wif_account_execution/lib/keyless.sh
#   GROUP_MATCH       Google group filter (default "name:AWS*")
#   FUNCTION_NAME     Lambda under test (default "SSOSyncFunction")

set -euo pipefail

AM_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"   # tests/attribute_map
ROOT_DIR="$(cd "$AM_DIR/../.." && pwd)"                       # artifact root
SSOSYNC="$ROOT_DIR/ssosync"
MAPS="$AM_DIR/maps"
GROUP_MATCH="${GROUP_MATCH:-name:AWS*}"
FUNCTION_NAME="${FUNCTION_NAME:-SSOSyncFunction}"
LOG_DIR="${LOG_DIR:-$ROOT_DIR/logs}"
mkdir -p "$LOG_DIR"

assert_log() { python3 "$AM_DIR/lib/assert_log.py" "$@"; }
source "$ROOT_DIR/tests/wif_account_execution/lib/keyless.sh"

# check <command...>: run an assertion but keep going if it fails, so a test
# reports every failed assertion. Call finish at the end of run.sh.
FAILED=0
check() { "$@" || FAILED=1; }
finish() {
  if [ "$FAILED" -ne 0 ]; then
    echo "=== TEST FAILED ==="
    exit 1
  fi
  echo "=== TEST PASSED ==="
}

require_env() {
  local v
  for v in "$@"; do
    if [ -z "${!v:-}" ]; then
      echo "ERROR: required environment variable $v is not set"
      exit 1
    fi
  done
}

# Python dependencies for import.py / export.py / lambda_logs.py.
setup_python() {
  pip3 install --quiet boto3==1.44.0
}

# Everything a CLI test needs: python deps, SCIM credentials, keyless Google
# authentication, the binary.
setup_cli() {
  require_env SCIMEndpointUrl SCIMAccessToken
  setup_python
  keyless_setup "$ROOT_DIR"
  "$SSOSYNC" --version
}

# run_ssosync <live|dry> <map-file|""> <log-file>
# Runs the groups sync method over GROUP_MATCH, including suspended users, with
# JSON debug logs captured to <log-file> (and echoed to the build log).
# Returns ssosync's exit code. "" for map-file means the built-in default map.
# A test can set the array SSOSYNC_EXTRA_ARGS (e.g. --precache-ous ...) before
# calling it; those arguments are appended to every run, convergence included.
SSOSYNC_EXTRA_ARGS=()
run_ssosync() {
  local mode=$1 map=$2 log=$3
  local args=(-t "$SCIMAccessToken" -e "$SCIMEndpointUrl" -s groups -g "$GROUP_MATCH"
              --suspended --log-format json --log-level debug)
  if [ -n "$map" ]; then args+=(--attribute-map-file "$map"); fi
  if [ "$mode" = "dry" ]; then args+=(--dry-run); fi
  args+=(${SSOSYNC_EXTRA_ARGS[@]+"${SSOSYNC_EXTRA_ARGS[@]}"})
  echo ">>> ssosync (keyless) mode=$mode map=${map:-built-in default} log=$log"
  local rc=0
  keyless_ssosync "${args[@]}" > "$log" 2>&1 || rc=$?
  # QUIET_RUN=1: don't echo the log (a caller that derives a value CodeBuild
  # does not know to mask, #447).
  if [ -z "${QUIET_RUN:-}" ]; then cat "$log"; fi
  echo "<<< ssosync exit=$rc"
  return $rc
}

# identity_store_region: the IAM Identity Center region, taken from the SCIM
# endpoint URL exactly as ssosync does (cmd/root.go getRegion). It can differ
# from the pipeline's region (AWS_REGION): the release staging Identity Center
# is in eu-west-1 while its pipelines run in us-east-2.
identity_store_region() {
  require_env SCIMEndpointUrl
  local r
  r=$(grep -oE '(af|il|ap|ca|eu|me|sa|us|cn|us-gov|us-iso|us-isob)-(central|north|northeast|northwest|south|southeast|southwest|east|west)-[1-9]' <<<"$SCIMEndpointUrl" | head -1)
  if [ -z "$r" ]; then
    echo "ERROR: no AWS region in SCIMEndpointUrl" >&2
    return 1
  fi
  echo "$r"
}

# Reset the Identity Store to the baseline. Every user and group is created as
# a local (unmanaged) record with no ExternalId.
reset_baseline() {
  local region
  region=$(identity_store_region)
  echo ">>> reset Identity Store to baseline (region $region)"
  python3 "$AM_DIR/import.py" --input-dir "$AM_DIR/baseline" --region "$region"
}

# Reset, then run ssosync live with the default map so it adopts the local
# records and sets their ExternalIds (its own SCIM tenant becomes the Issuer).
# Afterwards every baseline user/group is a managed record matched by ExternalId.
reset_and_adopt() {
  reset_baseline
  run_ssosync live "" "$LOG_DIR/adopt.log"
  assert_log summary "$LOG_DIR/adopt.log" --users create=0 delete=0 recreate=0
}

# assert_converged <map-file|""> <log-file>
# A dry-run after a live sync must propose no user, group or membership change.
# In dry-run mode the Change Summary reports what WOULD change in a live run, so
# convergence means every summary count is zero (and, consistently, there are no
# "DRY RUN: Would ..." actions). Returns non-zero if ANY step fails.
assert_converged() {
  local map=$1 log=$2 rc=0
  run_ssosync dry "$map" "$log" || rc=1
  assert_log converged "$log" || rc=1
  assert_log dryrun "$log" || rc=1
  return $rc
}

# assert_api_aws_equivalent <first-run-log> <log-file>   (#447)
# <first-run-log> is a dry-run log made with SCIMEndpointUrl (the
# scim.<region>.amazonaws.com form). Runs ssosync once more in --dry-run on the
# same Identity Store with the endpoint rewritten to scim.<region>.api.aws and
# proves the two forms are the same tenant: same non-empty IssuerId and expected
# issuer, every record still managed (Equal), nothing adopted, created or
# deleted. FAILS (never skips) if the api.aws host does not resolve or the run
# fails. The derived URL is not a CodeBuild-masked value, so the run is not
# echoed and the tenant id is scrubbed from <log-file> afterwards.
# SSOSYNC_SKIP_API_AWS_CHECK=1 opts out (prints that it did).
assert_api_aws_equivalent() {
  local first=$1 log=$2 rc=0 host tenant alt
  if [ "${SSOSYNC_SKIP_API_AWS_CHECK:-}" = "1" ]; then
    echo "SKIPPED (SSOSYNC_SKIP_API_AWS_CHECK=1): api.aws endpoint check"
    return 0
  fi
  case "$SCIMEndpointUrl" in
    *.amazonaws.com/*) ;;
    *) echo "FAIL: SCIMEndpointUrl is not the scim.<region>.amazonaws.com form, cannot derive the api.aws form"; return 1 ;;
  esac
  alt="${SCIMEndpointUrl/.amazonaws.com\//.api.aws/}"
  host=$(sed -E 's#^https?://([^/]+)/.*#\1#' <<<"$alt")
  tenant=$(sed -E 's#^https?://[^/]+/([^/]+)/.*#\1#' <<<"$alt")
  if ! python3 -c 'import socket,sys; socket.getaddrinfo(sys.argv[1], 443)' "$host" 2>/dev/null; then
    echo "FAIL: $host does not resolve from this build; the api.aws endpoint form cannot be tested here"
    return 1
  fi
  echo ">>> api.aws form: $host resolves; dry-run with the endpoint rewritten (not echoed)"
  QUIET_RUN=1 SCIMEndpointUrl="$alt" run_ssosync dry "" "$log" || rc=1
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: ssosync failed with the api.aws endpoint (scrubbed log tail follows)"
    sed "s#$tenant#<tenant>#g" "$log" | tail -n 20
  fi
  assert_log sameissuer "$first" "$log" || rc=1
  assert_log summary "$log" --users adoptForeign=0 create=0 delete=0 --groups adoptForeign=0 create=0 delete=0 || rc=1
  assert_log same "$first" "$log" || rc=1
  assert_log converged "$log" || rc=1
  assert_log dryrun "$log" || rc=1
  sed "s#$tenant#<tenant>#g" "$log" > "$log.scrubbed" && mv "$log.scrubbed" "$log"
  return $rc
}
# assert_dry_run <log-file>
# The log is from a dry run whose Change Summary matches the actions it says it
# WOULD have taken (one "DRY RUN: Would ..." line per summarised change).
assert_dry_run() { assert_log dryrun "$1"; }

# invoke_lambda <log-file>
# Invokes FUNCTION_NAME synchronously, fails on FunctionError, then collects the
# function's CloudWatch log lines for THIS invocation (by its request id) into
# <log-file>. The 5 s start margin allows for clock skew; the request id keeps
# the end of a previous invocation out of the log.
invoke_lambda() {
  local log=$1
  local start=$(( ($(date +%s) - 5) * 1000 ))
  echo ">>> invoke $FUNCTION_NAME"
  python3 "$AM_DIR/lib/lambda_invoke.py" --function-name "$FUNCTION_NAME" \
    --response "$ROOT_DIR/response.json" --out "$ROOT_DIR/invoke.json"
  if jq -e 'has("FunctionError")' "$ROOT_DIR/invoke.json" > /dev/null; then
    echo "FAIL: Lambda returned FunctionError"
    cat "$ROOT_DIR/response.json"
    return 1
  fi
  local request_id
  request_id=$(jq -er '.RequestId' "$ROOT_DIR/invoke.json")
  python3 "$AM_DIR/lib/lambda_logs.py" --log-group "/aws/lambda/$FUNCTION_NAME" \
    --start "$start" --request-id "$request_id" --out "$log"
  cat "$log"
}

# readback_users <dir>
# Exports the Identity Store, every field as ListUsers returns it, to
# <dir>/users.json (and <dir>/groups.json), so a test can check what IAM
# Identity Center actually stored.
readback_users() {
  python3 "$AM_DIR/export.py" --all-fields --output-dir "$1" --region "$(identity_store_region)"
}

# assert_user_field <users.json> <username> <jq-path> <expected>
# The user whose UserName is <username> (compared in lower case; pass it lower
# case) has <expected> at <jq-path>, such as .NickName or .Name.Formatted. An
# absent field reads as "". Fails if the user is missing or the value differs.
assert_user_field() {
  local file=$1 user=$2 path=$3 want=$4 got
  if ! got=$(jq -er --arg u "$user" \
      "[.[] | select(.UserName | ascii_downcase == \$u)] | if length == 1 then .[0] | (($path) // \"\") else error(\"user not found\") end" \
      "$file"); then
    echo "FAIL: $user not found once in $file"
    return 1
  fi
  if [ "$got" != "$want" ]; then
    echo "FAIL: $user $path: want '$want' got '$got'"
    return 1
  fi
  echo "ok: $user $path = '$got'"
}
