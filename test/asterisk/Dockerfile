# One image for both the PBX and the phone: Asterisk 24.0.0 from the official
# release tarball. Disposable, for tests only.
FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
	build-essential curl ca-certificates pkg-config bzip2 patch \
	libedit-dev libjansson-dev libsqlite3-dev libxml2-dev libssl-dev uuid-dev
RUN set -eu; \
	curl -fsSL -o /tmp/asterisk.tar.gz https://github.com/asterisk/asterisk/releases/download/24.0.0/asterisk-24.0.0.tar.gz; \
	echo "ece42a75bc965180007c56b03f2fd1dc8484eb84fc4cddc090db0ee5d5da1af9  /tmp/asterisk.tar.gz" | sha256sum -c -; \
	mkdir /src; tar xzf /tmp/asterisk.tar.gz -C /src --strip-components=1; \
	cd /src; \
	./configure --with-pjproject-bundled; \
	make -j"$(nproc)"; \
	make install; \
	cd /; rm -rf /src /tmp/asterisk.tar.gz
CMD ["asterisk", "-f"]
