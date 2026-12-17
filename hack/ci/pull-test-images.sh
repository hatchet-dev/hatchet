#!/usr/bin/env bash
# Best-effort prefetch while setup-go and compilation run. The harness still
# resolves its own images and pulls on a miss if the dependency versions change.
images=(testcontainers/sshd:1.4.0 testcontainers/ryuk:0.14.0 postgres:17-alpine)
if [[ ${TESTING_MATRIX_RABBITMQ_ENABLED:-false} == true ]]; then
  images+=(rabbitmq:3-management-alpine)
fi
for image in "${images[@]}"; do
  docker pull "$image" > "${RUNNER_TEMP}/pull-${image##*/}.log" 2>&1 &
done
