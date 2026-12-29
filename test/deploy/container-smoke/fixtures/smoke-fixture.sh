#!/bin/sh
set -eu
umask 077
printf '%s\n' SMOKE_BODY_RESULT_61A7 > /state/fixture-result
printf '%s\n' SMOKE_BODY_RESULT_61A7
