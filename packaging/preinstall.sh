#!/bin/sh
# Creates the user that the service runs as. This has to come before the files,
# because two of the directories belong to it. An existing user is left alone.
set -e
getent group atomiser >/dev/null || groupadd --system atomiser
getent passwd atomiser >/dev/null || useradd --system --gid atomiser --no-create-home \
	--home-dir /opt/atomiser --shell /usr/sbin/nologin --comment "Atomiser" atomiser
