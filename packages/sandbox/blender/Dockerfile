FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd

# renovate: datasource=github-tags depName=blender/blender
ARG BLENDER_VERSION=v5.3.1
ARG BLENDER_SHA256=32949925325bb85ee4273ea4c05841aa7abad81c5549c1543409f6824bc182fe

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN export DEBIAN_FRONTEND=noninteractive \
    && apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
    && if [ "$(dpkg --print-architecture)" = amd64 ]; then \
        apt-get install -y --no-install-recommends \
            xz-utils \
            libgl1 \
            libx11-6 \
            libxi6 \
            libxrender1 \
            libxfixes3 \
            libxkbcommon0 \
            libsm6 \
            libxxf86vm1 \
            libxrandr2 \
            libxext6 \
            libxcursor1 \
            libfontconfig1 \
            libegl1 \
            libwayland-client0 \
            libdecor-0-0 \
        && version="${BLENDER_VERSION#v}" \
        && curl -fsSL -o /tmp/blender.tar.xz \
            "https://mirrors.ocf.berkeley.edu/blender/release/Blender${version%.*}/blender-${version}-linux-x64.tar.xz" \
        && printf '%s  /tmp/blender.tar.xz\n' "${BLENDER_SHA256}" | sha256sum -c - \
        && mkdir /opt/blender \
        && tar -xJf /tmp/blender.tar.xz --strip-components=1 -C /opt/blender \
        && rm -rf /opt/blender/*/python/bin/pip* /opt/blender/*/python/lib/python*/ensurepip \
            /opt/blender/*/python/lib/python*/site-packages/{pip*,setuptools*,_distutils_hack,distutils-precedence.pth,pkg_resources,requests*,urllib3*} \
        && rm /tmp/blender.tar.xz \
        && ln -s /opt/blender/blender /usr/local/bin/blender; \
    else \
        apt-get install -y --no-install-recommends blender; \
    fi \
    && rm -rf /var/lib/apt/lists/* \
    && blender --version \
    && groupmod -n sandbox ubuntu \
    && usermod -l sandbox -d /home/sandbox -m ubuntu \
    && install -d -o 1000 -g 1000 /workspace

COPY --chmod=755 ./packages/sandbox/worker.sh /usr/local/bin/sandbox-worker
COPY --chmod=755 ./packages/sandbox/blender/render.sh /usr/local/bin/sandbox-blender

ENV HOME=/home/sandbox

USER 1000:1000
WORKDIR /workspace

ENTRYPOINT ["/usr/local/bin/sandbox-worker"]
CMD ["/usr/local/bin/sandbox-blender"]
