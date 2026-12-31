#!/bin/sh
# Runs as uid 1000 in the rootless BuildKit image. Inputs are fixed by the recipe.
set -eu
set -o pipefail
remaining=$((LAB_END - $(date +%s)))
[ "$remaining" -gt 0 ] || { echo "Window closed before build" >&2; exit 1; }
mkdir -p /tmp/context
cd /tmp/context
cat > /tmp/buildkitd.toml <<'EOF'
[worker.oci]
  gc = true
  maxUsedSpace = "40GB"
EOF
export BUILDKITD_FLAGS="--config=/tmp/buildkitd.toml --oci-worker-no-process-sandbox"
if [ "$LAB_RECIPE" = fixture ]; then
    printf 'tf_commit=%s\n' "$LAB_REVISION" > BUILD-INFO
    # The argument check belongs to the generated fixture.
    # shellcheck disable=SC2016
    printf '#!/bin/sh\nset -eu\ntest "$1" = smoke\necho "FIXTURE %s"\n' "$LAB_REVISION" > tf-cuda-test
    cat > Dockerfile <<'EOF'
FROM scratch
COPY BUILD-INFO /
COPY --chmod=0755 tf-cuda-test /
EOF
else
    timeout -k 2 "$remaining" wget -T 30 -O Dockerfile "$LAB_DOCKERFILE"
    echo "$LAB_DOCKERFILE_SHA  Dockerfile" | sha256sum -c -
    # The pinned build stage needs no local COPY inputs. Export only the test and provenance.
    cat >> Dockerfile <<'EOF'

FROM scratch AS smoke-output
COPY --from=build /opt/tensorfold/BUILD-INFO /opt/tensorfold/bin/tf-cuda-test /
EOF
fi
remaining=$((LAB_END - $(date +%s)))
[ "$remaining" -gt 0 ] || exit 1
# A child of the daemonless helper can outlive BusyBox timeout's direct target.
# A pipe to tee would keep PID 1 waiting for that child instead of exiting.
rc=0
timeout -k 2 "$remaining" buildctl-daemonless.sh build --frontend dockerfile.v0 \
    --local context=. --local dockerfile=. --progress=plain \
    --output type=local,dest=/out "$@" > /out/build.log 2>&1 || rc=$?
tail -c 262144 /out/build.log
[ "$rc" -eq 0 ] || exit "$rc"
cd /out
test -x tf-cuda-test
grep -Fx "tf_commit=$LAB_REVISION" BUILD-INFO
sha256sum tf-cuda-test BUILD-INFO build.log > SHA256SUMS
