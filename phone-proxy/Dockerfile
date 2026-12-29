# The server end of the phone proxy: an SSH server that does nothing but let the phone
# publish its proxy on :1080 of the Compose network. See README.md.
FROM alpine:3.23

# An account created with -D is locked, and sshd refuses keys for locked accounts; "*" is
# "no password" without the lock.
RUN apk add --no-cache openssh-server \
    && adduser -D -H -s /sbin/nologin phone \
    && sed -i 's/^phone:!/phone:*/' /etc/shadow

COPY sshd_config /etc/ssh/sshd_config
COPY entrypoint.sh /usr/local/bin/entrypoint.sh

EXPOSE 2222
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
