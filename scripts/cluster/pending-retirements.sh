#!/bin/sh

set -eu

pending=$(pulumi stack output --stack "$1" --json VpsPendingRetirements)
printf '%s\n' "${pending}" | jq -es --arg pass "$2" '
  if length != 1 or (.[0] | type != "array" or any(.[]; type != "string" or length == 0)) then
    error("Invalid VpsPendingRetirements output")
  elif $pass == "2" and .[0] != [] then
    error("Node retirements still pending after two Pulumi updates")
  else .[0] | length end'
