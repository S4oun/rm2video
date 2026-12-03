# Image for running `make check` in a container, as CI does: Go 1.24,
# golangci-lint v2.5, Python with ruff/pytest/jsonschema, and ffmpeg for
# the assembler tests (docs/adr/0015-ffmpeg-assembler.md).
#
# Build:  docker build -t rm2v-check:latest scripts/check-image
# Run from the repository root (Git Bash on Windows):
#   MSYS_NO_PATHCONV=1 docker run --rm -v "$(pwd -W):/src:ro" rm2v-check:latest \
#     bash -c 'mkdir /work && cd /src && tar --exclude=./.git --exclude=./out -cf - . | tar -xf - -C /work && cd /work && make check'
FROM golangci/golangci-lint:v2.5.0 AS lint

FROM golang:1.24-bookworm
RUN apt-get update \
 && apt-get install -y --no-install-recommends python3 python3-venv ffmpeg \
 && rm -rf /var/lib/apt/lists/*
RUN python3 -m venv /opt/py \
 && /opt/py/bin/pip install --no-cache-dir "jsonschema>=4.20" "pytest>=8" "ruff>=0.6"
ENV PATH=/opt/py/bin:$PATH
COPY --from=lint /usr/bin/golangci-lint /usr/bin/golangci-lint
RUN git config --global --add safe.directory /src
WORKDIR /src
