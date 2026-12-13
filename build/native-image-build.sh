#!/usr/bin/env bash
# Build the standalone geyserlite ELF. Run from the directory that holds
# Geyser-Standalone.jar and agent-config (WORKDIR /build in build/Dockerfile).
#
# The single retry below exists for one measured failure class: on a cold-cache
# `push: main` the analysis phase has died with
# `java.lang.OutOfMemoryError: Java heap space` partway through analysis, on both
# architectures, while the same tree and flags succeeded on a later attempt (run
# 49161709682 and its rerun, healthy cold runs 49146941271 and 49166521635). That
# is a backing failure, not a demand failure — build/flags.sh carries the band of
# heap caps that were measured to work and the two that were measured not to.
#
# The retry is *not* a substitute for a workable cap: with the cap at 8g both
# attempts died at 71 s and 161 s (run 49172862790), because 8g is below what the
# analysis wants. Keep the cap in the band and this stays a transient-failure
# net that is visible in the log (::warning), never a silent absorb.
#
# `-J-Xlog:gc` keeps the heap growth curve in the job log, so the next failure
# shows whether the builder ran out of room or out of demand.
set -uo pipefail

# What does this container think its memory budget is? The heap has been seen to
# stop growing at ~8.3-9.1 GiB with a 10.5 GiB `-Xmx` and ~14.5 GiB available on
# the runner, which is what a cgroup or rlimit ceiling looks like from inside.
echo "--- builder budget ---"
cat /sys/fs/cgroup/memory.max 2>/dev/null \
    || cat /sys/fs/cgroup/memory/memory.limit_in_bytes 2>/dev/null \
    || echo "no cgroup memory limit visible"
printf 'ulimit -v: %s\n' "$(ulimit -v)"
head -3 /proc/meminfo

source /work/build/flags.sh

attempt=1
while : ; do
    if native-image "${NI_FLAGS_COMMON[@]}" \
        -J-Xlog:gc \
        -jar Geyser-Standalone.jar \
        --parallelism="${NI_PARALLELISM:-2}" \
        -o geyserlite; then
        break
    fi
    if [ "$attempt" -ge 2 ]; then
        echo "::error::native-image failed twice; see the builder memory notes in build/README.md"
        exit 1
    fi
    echo "::warning title=native-image OOM::first native-image attempt failed; retrying once (see build/README.md, builder memory)"
    attempt=$((attempt + 1))
    rm -f geyserlite
done

strip geyserlite
