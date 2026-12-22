# Disposable validation image, separate from the pinned build runtime.
FROM debian:13-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      systemd docker.io docker-cli wireguard-tools nftables python3 \
    && rm -rf /var/lib/apt/lists/*
COPY firewall.nft /tmp/firewall.nft
COPY host/ /opt/cuenca/deployment/host/
COPY host/systemd/ /etc/systemd/system/
# The drop-ins that host/configure.py writes on a host with the data filesystem.
RUN for unit in cuenca-host.service cuenca-attempt@.service cuenca-attempts.path; do \
      mkdir -p /etc/systemd/system/$unit.d && \
      printf '[Unit]\nRequires=cuenca-data.service\nAfter=cuenca-data.service\n' > /etc/systemd/system/$unit.d/data.conf; \
    done && \
    printf '[Service]\nRuntimeMaxSec=7800\n' > /etc/systemd/system/cuenca-attempt@.service.d/deadline.conf
RUN systemd-analyze verify /etc/systemd/system/cuenca-host.service \
      /etc/systemd/system/cuenca-attempt@.service \
      /etc/systemd/system/cuenca-attempts.path \
      /etc/systemd/system/cuenca-attempts.service \
      /etc/systemd/system/cuenca-firewall.service \
      /etc/systemd/system/cuenca-data.service
