FROM --platform=linux/amd64 golang:1.26-bookworm

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates wget xvfb xauth fonts-noto-cjk \
    && wget -q -O /tmp/chrome.deb https://dl.google.com/linux/direct/google-chrome-stable_current_amd64.deb \
    && apt-get install -y --no-install-recommends /tmp/chrome.deb \
    && rm -rf /tmp/chrome.deb /var/lib/apt/lists/*

RUN useradd --create-home tester \
    && mkdir -p /home/tester/go /home/tester/.cache \
    && chown -R tester:tester /home/tester
USER tester
ENV GOPATH=/home/tester/go GOCACHE=/home/tester/.cache/go-build GOFLAGS=-buildvcs=false
WORKDIR /src
