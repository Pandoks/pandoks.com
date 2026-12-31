FROM pytorch/pytorch:2.16.0-cuda13.2-cudnn9-runtime@sha256:e3daa7ec5ffce5a621b66c6276b8a8ba7fa408299ce11d0b48346e8b1fbbb8dd

# renovate: datasource=pypi depName=setuptools
ARG SETUPTOOLS_VERSION=84.2.1

# NOTE: kernel headers hold nearly all of the base image's CVEs and only compilers use them, so remove them instead of upgrading.
RUN export DEBIAN_FRONTEND=noninteractive \
    && apt-get update && apt-get purge -y linux-libc-dev \
    && apt-get upgrade -y && apt-get install -y --no-install-recommends curl \
    && rm -rf /var/lib/apt/lists/* \
    && pip install --break-system-packages --no-cache-dir "setuptools==${SETUPTOOLS_VERSION}" \
    && pip uninstall --break-system-packages -y pip

COPY --chmod=755 ./packages/sandbox/worker.sh /usr/local/bin/sandbox-worker

ENV HOME=/home/sandbox

USER 1000:1000
WORKDIR /workspace

ENTRYPOINT ["/usr/local/bin/sandbox-worker"]
CMD ["python3", "/workspace/input"]
