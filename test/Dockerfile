# Server uji: Ubuntu dengan sshd dan sudo, plus systemd untuk uji boot.
ARG UBUNTU=24.04
FROM ubuntu:${UBUNTU}
# sudo-rs adalah sudo bawaan Ubuntu sejak 26.04.
# Hanya untuk build di belakang proxy TLS; tanpa secret, apt memakai bawaannya.
ARG APT_PROXY=
ARG UBUNTU
RUN --mount=type=secret,id=ca,mode=0444 \
    if [ -n "$APT_PROXY" ]; then \
      sed -i 's|http://|https://|' /etc/apt/sources.list /etc/apt/sources.list.d/*.sources 2>/dev/null; \
      set -- -o Acquire::https::Proxy="$APT_PROXY" -o Acquire::https::CaInfo=/run/secrets/ca; \
    fi; \
    apt-get "$@" update && \
    DEBIAN_FRONTEND=noninteractive apt-get "$@" install -y --no-install-recommends \
      openssh-server openssh-client sudo curl ca-certificates less systemd systemd-sysv \
      $(dpkg --compare-versions "$UBUNTU" ge 26.04 && echo sudo-rs) && \
    rm -rf /var/lib/apt/lists/*
# Admin yang menjalankan curl | sudo bash, seperti user sungguhan.
RUN useradd -m -s /bin/bash admin && echo 'admin ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/admin
RUN mkdir -p /run/sshd
CMD ["/usr/sbin/sshd", "-D", "-e"]
