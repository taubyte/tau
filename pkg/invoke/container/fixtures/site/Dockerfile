# A page, a file holding the build's GREETING, and a last stage that never serves:
# an image that answers was built from the stage named, with its arguments, from a
# context its .dockerignore was applied to.
FROM busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662 AS serve
ARG GREETING=unset
COPY . /src
RUN test ! -e /src/notes.md && mkdir /www && cp /src/www/index.html /www/ && echo "$GREETING" > /www/greeting.txt && rm -rf /src
CMD ["sh", "-c", "exec httpd -f -p \"$PORT\" -h /www"]

FROM serve AS unserved
CMD ["false"]
