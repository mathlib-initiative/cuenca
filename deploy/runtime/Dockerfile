# Shared runtime. Each build mounts its selected toolchain at /opt/lean.
ARG BASE_IMAGE
FROM ${BASE_IMAGE}
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates gcc g++ make git curl python3 zstd \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /opt/lean /home/cuenca && chown 10001:10001 /home/cuenca
COPY bin/ /opt/cuenca/
# The host programs that the build user runs from the runtime (deploy/host/launch.py, software.py).
COPY host/ /opt/cuenca/host/
ENV PATH=/opt/lean/bin:/opt/cuenca:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    LEAN_SYSROOT=/opt/lean HOME=/home/cuenca
USER 10001:10001
WORKDIR /tmp
CMD ["/opt/cuenca/cuenca-host", "--help"]
