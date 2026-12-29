package nginxconf

// DefaultNginxConf is injected into a pushed working directory when the
// bundle does not provide its own nginx.conf. It follows the standard nginx
// layout: conf.d/*.conf drop-ins plus the dockroll-managed upstreams tree.
const DefaultNginxConf = `# Written by dockroll because the bundle did not provide nginx.conf.
worker_processes auto;
error_log /dev/stderr warn;
pid /var/run/nginx.pid;

events {
    worker_connections 1024;
}

http {
    include /etc/nginx/mime.types;
    default_type application/octet-stream;

    log_format main '$remote_addr - $remote_user [$time_local] "$request" '
                    '$status $body_bytes_sent "$http_referer" '
                    '"$http_user_agent" "$http_x_forwarded_for"';
    access_log /dev/stdout main;

    sendfile on;
    keepalive_timeout 65;

    include /etc/nginx/conf.d/*.conf;
    include /etc/nginx/upstreams/*.conf;
}
`

// DefaultMimeTypes is injected when the bundle does not provide mime.types;
// mounting a working directory at /etc/nginx hides the image's copy.
const DefaultMimeTypes = `types {
    text/html                 html htm;
    text/css                  css;
    text/plain                txt;
    text/xml                  xml;
    text/javascript           js mjs;
    application/json          json;
    application/pdf           pdf;
    application/wasm          wasm;
    application/octet-stream  bin exe dmg;
    image/png                 png;
    image/jpeg                jpg jpeg;
    image/gif                 gif;
    image/svg+xml             svg svgz;
    image/webp                webp;
    image/x-icon              ico;
    font/woff                 woff;
    font/woff2                woff2;
    font/ttf                  ttf;
    font/otf                  otf;
    application/gzip          gz;
    application/zip           zip;
}
`

// DefaultHostNginxConf is the host-mode variant: a bare-metal nginx is started
// by the system service, where /dev/stderr and /dev/stdout are not usable and
// the distro pid path is /run/nginx.pid.
const DefaultHostNginxConf = `# Written by dockroll because the bundle did not provide nginx.conf.
worker_processes auto;
error_log /var/log/nginx/error.log warn;
pid /run/nginx.pid;

events {
    worker_connections 1024;
}

http {
    include /etc/nginx/mime.types;
    default_type application/octet-stream;

    log_format main '$remote_addr - $remote_user [$time_local] "$request" '
                    '$status $body_bytes_sent "$http_referer" '
                    '"$http_user_agent" "$http_x_forwarded_for"';
    access_log /var/log/nginx/access.log main;

    sendfile on;
    keepalive_timeout 65;

    include /etc/nginx/conf.d/*.conf;
    include /etc/nginx/upstreams/*.conf;
}
`

// defaultNginxConf picks the template for the current nginx form.
func (m *Manager) defaultNginxConf() string {
	if m.hostMode {
		return DefaultHostNginxConf
	}
	return DefaultNginxConf
}
