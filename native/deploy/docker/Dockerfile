# wscyber-hub 运行时镜像：只封装已构建的静态二进制与依赖许可，不在镜像里编译。
# 构建上下文由 scripts/release-build.py 生成（dist/<版本>/image-context/），
# 内含 wscyber-hub 与 licenses/。
FROM debian:bookworm-slim

ARG VERSION=dev
LABEL org.opencontainers.image.title="wscyber-hub" \
      org.opencontainers.image.description="wscyber Web/API 安全研究平台 Hub" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.source="https://github.com/Y10ng/wscyber" \
      org.opencontainers.image.licenses="Apache-2.0"

# chromium 供浏览器/爬虫工具使用；fonts-droid-fallback 供证据图 CJK 回退。
# DEBIAN_MIRROR 可在网络受限的构建机上换成镜像源，默认官方源。
ARG DEBIAN_MIRROR=http://deb.debian.org/debian
ARG DEBIAN_SECURITY=http://deb.debian.org/debian-security
RUN for f in /etc/apt/sources.list /etc/apt/sources.list.d/*.sources /etc/apt/sources.list.d/*.list; do \
      [ -f "$f" ] || continue; \
      sed -i "s|http://deb.debian.org/debian-security|${DEBIAN_SECURITY}|g; s|http://deb.debian.org/debian|${DEBIAN_MIRROR}|g" "$f"; \
    done \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates chromium fonts-droid-fallback tzdata tini \
      curl jq python3 openssl proxychains4 \
 && rm -rf /var/lib/apt/lists/*

RUN groupadd --gid 10001 wscyber \
 && useradd --uid 10001 --gid 10001 --create-home --home-dir /var/lib/wscyber/home wscyber \
 && mkdir -p /var/lib/wscyber/state \
 && chown -R 10001:10001 /var/lib/wscyber

COPY --chmod=0755 wscyber-hub /usr/local/bin/wscyber-hub
COPY licenses /usr/share/wscyber/licenses

ENV HOME=/var/lib/wscyber/home \
    WSCYBER_LISTEN=0.0.0.0:8080 \
    WSCYBER_STATE_DIR=/var/lib/wscyber/state \
    CYBER_BROWSER_PATH=/usr/bin/chromium \
    TZ=UTC

USER 10001:10001
WORKDIR /var/lib/wscyber/home
VOLUME ["/var/lib/wscyber"]
EXPOSE 8080
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s CMD ["wscyber-hub","healthcheck"]
ENTRYPOINT ["tini","--","wscyber-hub"]
CMD ["serve"]
