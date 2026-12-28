# TLS and Reverse Proxy

Serve MaxIOFS over HTTPS before clients reach it from outside your network.
There are two ways:

- **A reverse proxy** (recommended): nginx, HAProxy, Caddy or a load
  balancer ends TLS and forwards to MaxIOFS on localhost.
- **TLS in MaxIOFS itself**: give it a certificate and key.

## Tell MaxIOFS who the proxy is

MaxIOFS takes the client's address from `X-Forwarded-For`, and the scheme
from `X-Forwarded-Proto`, only when the request comes from a proxy listed in
`trusted_proxies`. List the address the proxy reaches MaxIOFS from:

```yaml title="config.yaml"
# A proxy on the same host, over IPv4 or IPv6
trusted_proxies: ["127.0.0.1", "::1"]

# A WAF or load balancer: every one of its nodes
# trusted_proxies: ["10.0.0.11", "10.0.0.12"]

# A WAF in front of a proxy on the same host: both
# trusted_proxies: ["127.0.0.1", "::1", "10.0.0.11", "10.0.0.12"]
```

Restart MaxIOFS after the change. In a cluster, set it on every node.

!!! warning "Without it, the audit log records the proxy"
    Every event shows the address of the proxy or the WAF, not who made the
    change. The sign-in rate limit counts everyone behind it as one client,
    and the `aws:SourceIp` condition of bucket policies tests its address.
    Events already recorded keep the address they have.

To check it, sign in to the console and look at the address of that sign-in in
**Audit Logs**:

| The audit log shows | Do this |
|---------------------|---------|
| Your own address | Nothing: it is right |
| `127.0.0.1` or `::1` | List both: the proxy is on the same host. If you opened the console on the server itself, it is your address |
| The address of a WAF, load balancer or proxy | List it, and those of its other nodes |
| Still the proxy's, once listed | Make the proxy send `X-Forwarded-For`. One that only passes TCP through cannot |

Each proxy adds to `X-Forwarded-For` and keeps what the one before it wrote, as
`$proxy_add_x_forwarded_for` does in nginx. List only addresses of proxies: a
client whose address is in the list can write any address in the audit log.

Set the public addresses too, so links and presigned URLs point at the proxy:

```yaml title="config.yaml"
public_api_url: https://s3.example.com
public_console_url: https://console.example.com
```

## nginx

Two names, one for S3 and one for the console:

```nginx title="/etc/nginx/sites-available/maxiofs"
# S3 API
server {
    listen 443 ssl http2;
    server_name s3.example.com;

    ssl_certificate     /etc/letsencrypt/live/s3.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/s3.example.com/privkey.pem;
    ssl_protocols TLSv1.2 TLSv1.3;

    # Objects of any size, streamed without buffering
    client_max_body_size 0;
    proxy_request_buffering off;
    proxy_buffering off;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}

# Web console
server {
    listen 443 ssl http2;
    server_name console.example.com;

    ssl_certificate     /etc/letsencrypt/live/console.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/console.example.com/privkey.pem;
    ssl_protocols TLSv1.2 TLSv1.3;

    client_max_body_size 0;
    proxy_request_buffering off;

    location / {
        proxy_pass http://127.0.0.1:8081;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        # Live notifications are a long-lived stream
        proxy_read_timeout 1h;
    }
}

server {
    listen 80;
    server_name s3.example.com console.example.com;
    return 301 https://$host$request_uri;
}
```

```bash
sudo ln -s /etc/nginx/sites-available/maxiofs /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx
```

!!! note "The `Host` header"
    S3 signatures include the host name. Always forward the original `Host`
    (`proxy_set_header Host $host`), or every signed request fails with
    `SignatureDoesNotMatch`.

### Certificates with Let's Encrypt

```bash
sudo apt install certbot python3-certbot-nginx
sudo certbot --nginx -d s3.example.com -d console.example.com
```

## HAProxy

```haproxy title="/etc/haproxy/haproxy.cfg"
frontend https
    bind *:443 ssl crt /etc/haproxy/certs/
    http-request set-header X-Forwarded-Proto https
    option forwardfor
    use_backend console if { hdr(host) -i console.example.com }
    default_backend s3

backend s3
    option httpchk GET /health
    server maxiofs 127.0.0.1:8080 check

backend console
    option httpchk GET /api/v1/health
    timeout server 1h
    server maxiofs 127.0.0.1:8081 check
```

For a cluster, list every node in both backends: see [Cluster](cluster.md).

## TLS in MaxIOFS

Without a proxy, give MaxIOFS the certificate and key:

=== "config.yaml"

    ```yaml
    enable_tls: true
    cert_file: /etc/maxiofs/tls/fullchain.pem
    key_file: /etc/maxiofs/tls/privkey.pem
    ```

=== "Flags"

    ```bash
    maxiofs --data-dir /var/lib/maxiofs \
      --tls-cert /etc/maxiofs/tls/fullchain.pem \
      --tls-key /etc/maxiofs/tls/privkey.pem
    ```

Both ports then serve HTTPS. The `maxiofs` user must be able to read the
key file. Restart the service after renewing the certificate.

## Post-quantum key exchange

MaxIOFS's TLS, on both ports and between the nodes of a cluster, offers the
hybrid post-quantum key exchange `X25519MLKEM768` by default, and `X25519` to a
client without it. There is nothing to configure.

Behind a proxy, the proxy decides. Caddy 2.10 and later offer it by default,
and so do nginx and HAProxy built with OpenSSL 3.5 or later, unless
`ssl_ecdh_curve` (nginx) or `curves` (HAProxy) names the groups without it.
The client's TLS library must offer it too.

## Static websites

Buckets can be served as websites under their own host names, such as
`my-site.web.example.com`. Point a wildcard DNS name at the proxy and set the
base name:

```yaml title="config.yaml"
website_hostname: web.example.com
```

Forward `*.web.example.com` to the S3 port like `s3.example.com`. The
website itself is turned on per bucket: see [Buckets](../console/buckets.md#static-website).
