# Renders the concept diagrams with build.sh on hosts without Chrome or ImageMagick.
FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    chromium \
    fonts-liberation \
    fonts-noto-color-emoji \
    imagemagick \
    && rm -rf /var/lib/apt/lists/*
COPY . /diagrams
ENV HOME=/tmp TZ=UTC LC_ALL=C.UTF-8 \
    CHROME=/usr/bin/chromium CHROME_ARGS=--no-sandbox \
    OUT=/output/concepts
USER 1000:1000
CMD ["bash", "/diagrams/build.sh"]
