#!/usr/bin/env bash
# Runs the e2e tests in an amd64 container with Chrome on a virtual display.
# Arguments go to `go test`, e.g. ./e2e/docker-test.sh -run 'TestNavigate'
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
image=browser-tools-e2e

docker build --platform linux/amd64 -q -t "$image" "$root/e2e" >/dev/null

# xvfb-run hangs as PID 1, because it waits for a signal from Xvfb. Chrome's
# sandbox needs the namespace syscalls that Docker's seccomp profile blocks.
docker run --rm --init --platform linux/amd64 --shm-size=1g \
    --security-opt seccomp=unconfined \
    -v "$root:/src:ro" \
    -v browser-tools-e2e-go:/home/tester/go \
    -v browser-tools-e2e-cache:/home/tester/.cache \
    -e BROWSER_TOOLS_TEST_BROWSER=chrome-stable \
    "$image" \
    xvfb-run -a go test -count=1 ./e2e/ "$@"
