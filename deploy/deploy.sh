#!/usr/bin/env bash
set -euo pipefail

VPS_HOST="${VPS_HOST:-84.46.254.178}"
VPS_USER="${VPS_USER:-root}"
DEPLOY_DIR="${DEPLOY_DIR:-/opt/price-checker-bot}"

# APP_DOMAIN is the landing. It is served by Cloudflare Pages (frontend/: `npm run
# deploy`), not by this server; the backend only needs it for APP_URL/CORS.
# API_DOMAIN must be a real DNS name that points to VPS_HOST.
APP_DOMAIN="${APP_DOMAIN:-surpricebot.com}"
API_DOMAIN="${API_DOMAIN:-pricebot-api.surpricebot.com}"
CERTBOT_EMAIL="${CERTBOT_EMAIL:-admin@${APP_DOMAIN}}"
ENABLE_CERTBOT="${ENABLE_CERTBOT:-1}"
BACKEND_HOST_PORT="${BACKEND_HOST_PORT:-18080}"

# Port 443 on this server belongs to the VPN (Remnawave/Xray Reality), so nginx serves
# the API on API_HTTPS_PORT instead. Cloudflare reaches it through an Origin Rule on the
# surpricebot.com zone: (http.host eq "pricebot-api.surpricebot.com" and ssl) ->
# destination port 8443. Plain HTTP still arrives on port 80, where nginx answers
# Let's Encrypt's HTTP-01 challenge from ACME_WEBROOT.
API_HTTPS_PORT="${API_HTTPS_PORT:-8443}"
ACME_WEBROOT="${ACME_WEBROOT:-/var/www/pricebot-acme}"

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REMOTE="${VPS_USER}@${VPS_HOST}"

dotenv_get() {
  local key="$1"
  local file="${PROJECT_ROOT}/.env"
  [[ -f "$file" ]] || return 0
  grep -E "^${key}=" "$file" | tail -n 1 | cut -d= -f2- || true
}

TELEGRAM_BOT_TOKEN="${TELEGRAM_BOT_TOKEN:-$(dotenv_get TELEGRAM_BOT_TOKEN)}"
BOT_USERNAME="${BOT_USERNAME:-$(dotenv_get BOT_USERNAME)}"
BOT_USERNAME="${BOT_USERNAME:-sur_price_bot}"
SCRAPER_COOKIES_FILE="${SCRAPER_COOKIES_FILE:-$(dotenv_get SCRAPER_COOKIES_FILE)}"
SCRAPER_PROXY_URL="${SCRAPER_PROXY_URL:-$(dotenv_get SCRAPER_PROXY_URL)}"
CF_RELAY_URL="${CF_RELAY_URL:-$(dotenv_get CF_RELAY_URL)}"
CF_RELAY_TOKEN="${CF_RELAY_TOKEN:-$(dotenv_get CF_RELAY_TOKEN)}"
OPEN_SERP_ENGINES="${OPEN_SERP_ENGINES:-$(dotenv_get OPEN_SERP_ENGINES)}"
OPEN_SERP_API_KEY="${OPEN_SERP_API_KEY:-$(dotenv_get OPEN_SERP_API_KEY)}"
SERPER_API_KEY="${SERPER_API_KEY:-$(dotenv_get SERPER_API_KEY)}"
SERPAPI_KEY="${SERPAPI_KEY:-$(dotenv_get SERPAPI_KEY)}"
SERPAPI_KEY_2="${SERPAPI_KEY_2:-$(dotenv_get SERPAPI_KEY_2)}"
GEMINI_API_KEY="${GEMINI_API_KEY:-$(dotenv_get GEMINI_API_KEY)}"
GEMINI_MODEL="${GEMINI_MODEL:-$(dotenv_get GEMINI_MODEL)}"
ADMIN_USERNAME="${ADMIN_USERNAME:-$(dotenv_get ADMIN_USERNAME)}"
ADMIN_PASSWORD="${ADMIN_PASSWORD:-$(dotenv_get ADMIN_PASSWORD)}"
ADMIN_TELEGRAM_IDS="${ADMIN_TELEGRAM_IDS:-$(dotenv_get ADMIN_TELEGRAM_IDS)}"
STARS_PRICE_BASIC="${STARS_PRICE_BASIC:-$(dotenv_get STARS_PRICE_BASIC)}"
STARS_PRICE_PRO="${STARS_PRICE_PRO:-$(dotenv_get STARS_PRICE_PRO)}"
PHONE_PROXY_PASSWORD="${PHONE_PROXY_PASSWORD:-$(dotenv_get PHONE_PROXY_PASSWORD)}"
PHONE_PROXY_PUBKEY="${PHONE_PROXY_PUBKEY:-$(dotenv_get PHONE_PROXY_PUBKEY)}"

if [[ -z "${TELEGRAM_BOT_TOKEN}" ]]; then
  echo "TELEGRAM_BOT_TOKEN is required. Export it or add it to .env." >&2
  exit 1
fi

if ! command -v docker >/dev/null 2>&1; then
  echo "Docker is required locally only for optional checks, but was not found. Continuing." >&2
fi

SSH_BASE=(ssh -o StrictHostKeyChecking=accept-new)
if [[ -n "${SSH_PASSWORD:-}" ]]; then
  if ! command -v sshpass >/dev/null 2>&1; then
    echo "SSH_PASSWORD is set, but sshpass is not installed. Install sshpass or use SSH key/password prompt." >&2
    exit 1
  fi
  SSH_BASE=(sshpass -p "${SSH_PASSWORD}" ssh -o StrictHostKeyChecking=accept-new)
fi

run_remote() {
  "${SSH_BASE[@]}" "$REMOTE" "$@"
}

echo "Deploy target: ${REMOTE}:${DEPLOY_DIR}"
echo "API/admin: https://${API_DOMAIN}"
echo "(Landing https://${APP_DOMAIN} is on Cloudflare Pages; deploy it with 'npm run deploy' in frontend/.)"

run_remote "mkdir -p '${DEPLOY_DIR}'"

# Clean previously-uploaded source before extracting the new tar. `tar -x` overwrites
# files but never deletes ones that no longer exist in the archive, so without this
# step files removed between deploys (e.g. deleted pages/modules) linger on the server
# and break the Docker build (astro/go still compile the stale sources). Preserve only
# server-generated state that lives in DEPLOY_DIR: .env.production and deploy/secrets.
echo "Cleaning stale source on server..."
run_remote "cd '${DEPLOY_DIR}' && \
  find . -mindepth 1 -maxdepth 1 ! -name '.env.production' ! -name 'deploy' -exec rm -rf {} + && \
  if [ -d deploy ]; then find deploy -mindepth 1 -maxdepth 1 ! -name 'secrets' -exec rm -rf {} +; fi"

echo "Uploading source..."
tar \
  --no-xattrs \
  --exclude='.git' \
  --exclude='.env' \
  --exclude='.env.*' \
  --exclude='./frontend' \
  --exclude='./phone-proxy/dist' \
	--exclude='admin/node_modules' \
	--exclude='admin/dist' \
  --exclude='backend/tmp' \
  --exclude='*.log' \
  -C "$PROJECT_ROOT" \
  -czf - . | run_remote "tar -xzf - -C '${DEPLOY_DIR}'"

echo "Preparing scraper cookies on server..."
run_remote "mkdir -p '${DEPLOY_DIR}/deploy/secrets' && chmod 700 '${DEPLOY_DIR}/deploy/secrets'"
if [[ -n "${SCRAPER_COOKIES_FILE}" && -f "${SCRAPER_COOKIES_FILE}" ]]; then
  tar -C "$(dirname "${SCRAPER_COOKIES_FILE}")" -czf - "$(basename "${SCRAPER_COOKIES_FILE}")" | \
    run_remote "tar -xzf - -C '${DEPLOY_DIR}/deploy/secrets' && mv '${DEPLOY_DIR}/deploy/secrets/$(basename "${SCRAPER_COOKIES_FILE}")' '${DEPLOY_DIR}/deploy/secrets/scraper-cookies.json' && chmod 600 '${DEPLOY_DIR}/deploy/secrets/scraper-cookies.json'"
else
  run_remote "if [[ ! -f '${DEPLOY_DIR}/deploy/secrets/scraper-cookies.json' ]]; then printf '%s\n' '{\"cookies\":[]}' > '${DEPLOY_DIR}/deploy/secrets/scraper-cookies.json'; chmod 600 '${DEPLOY_DIR}/deploy/secrets/scraper-cookies.json'; fi"
fi

echo "Preparing production env on server..."
run_remote "cd '${DEPLOY_DIR}' && \
  touch .env.production && chmod 600 .env.production && \
  if ! grep -q '^COMPOSE_PROJECT_NAME=' .env.production; then echo COMPOSE_PROJECT_NAME=pricebot >> .env.production; fi && \
  if ! grep -q '^POSTGRES_PASSWORD=' .env.production; then echo POSTGRES_PASSWORD=\$(openssl rand -hex 24) >> .env.production; fi && \
  if ! grep -q '^BETTER_AUTH_SECRET=' .env.production; then echo BETTER_AUTH_SECRET=\$(openssl rand -hex 32) >> .env.production; fi && \
  if ! grep -q '^ADMIN_TOKEN=' .env.production; then echo ADMIN_TOKEN=\$(openssl rand -hex 32) >> .env.production; fi && \
  grep -v -E '^(APP_DOMAIN|API_DOMAIN|FRONTEND_HOST_PORT|BACKEND_HOST_PORT|TELEGRAM_BOT_TOKEN|BOT_USERNAME|SCRAPER_PROXY_URL|CF_RELAY_URL|CF_RELAY_TOKEN|OPEN_SERP_ENGINES|OPEN_SERP_API_KEY|SERPER_API_KEY|SERPAPI_KEY|SERPAPI_KEY_2|GEMINI_API_KEY|GEMINI_MODEL|ADMIN_USERNAME|ADMIN_PASSWORD|ADMIN_TELEGRAM_IDS|STARS_PRICE_BASIC|STARS_PRICE_PRO|PHONE_PROXY_PASSWORD|PHONE_PROXY_PUBKEY)=' .env.production > .env.production.tmp && mv .env.production.tmp .env.production && \
  printf '%s\n' \
    'APP_DOMAIN=${APP_DOMAIN}' \
    'API_DOMAIN=${API_DOMAIN}' \
    'BACKEND_HOST_PORT=${BACKEND_HOST_PORT}' \
    'TELEGRAM_BOT_TOKEN=${TELEGRAM_BOT_TOKEN}' \
    'BOT_USERNAME=${BOT_USERNAME}' \
    'SCRAPER_PROXY_URL=${SCRAPER_PROXY_URL}' \
    'CF_RELAY_URL=${CF_RELAY_URL}' \
    'CF_RELAY_TOKEN=${CF_RELAY_TOKEN}' \
    'OPEN_SERP_ENGINES=${OPEN_SERP_ENGINES}' \
    'OPEN_SERP_API_KEY=${OPEN_SERP_API_KEY}' \
    'SERPER_API_KEY=${SERPER_API_KEY}' \
    'SERPAPI_KEY=${SERPAPI_KEY}' \
    'SERPAPI_KEY_2=${SERPAPI_KEY_2}' \
    'GEMINI_API_KEY=${GEMINI_API_KEY}' \
    'GEMINI_MODEL=${GEMINI_MODEL}' \
    'ADMIN_USERNAME=${ADMIN_USERNAME}' \
    'ADMIN_PASSWORD=${ADMIN_PASSWORD}' \
    'ADMIN_TELEGRAM_IDS=${ADMIN_TELEGRAM_IDS}' \
    'STARS_PRICE_BASIC=${STARS_PRICE_BASIC}' \
    'STARS_PRICE_PRO=${STARS_PRICE_PRO}' \
    'PHONE_PROXY_PASSWORD=${PHONE_PROXY_PASSWORD}' \
    'PHONE_PROXY_PUBKEY=${PHONE_PROXY_PUBKEY}' >> .env.production"

echo "Installing Docker on server if needed..."
run_remote "if ! command -v docker >/dev/null 2>&1; then curl -fsSL https://get.docker.com | sh; fi"

echo "Docker/Compose on server:"
run_remote "docker --version || true; docker compose version || true; docker-compose version || true; docker-compose-v2 version || true"

echo "Installing Docker Compose on server if needed..."
run_remote "if ! docker compose version >/dev/null 2>&1 && ! command -v docker-compose >/dev/null 2>&1 && ! command -v docker-compose-v2 >/dev/null 2>&1; then \
  apt-get update && \
  (apt-get install -y docker-compose-plugin || apt-get install -y docker-compose-v2 || apt-get install -y docker-compose); \
fi"

echo "Building services sequentially, then starting containers..."
run_remote "cd '${DEPLOY_DIR}' && set -a && . ./.env.production && set +a && export COMPOSE_FILE=deploy/docker-compose.prod.yml && if docker compose version >/dev/null 2>&1; then compose_cmd='docker compose'; elif command -v docker-compose >/dev/null 2>&1; then compose_cmd='docker-compose'; elif command -v docker-compose-v2 >/dev/null 2>&1; then compose_cmd='docker-compose-v2'; else echo 'Docker Compose is not installed. Install docker-compose-plugin, docker-compose-v2, or docker-compose.' >&2; exit 1; fi; for service in curl-cffi firefox-renderer phone-gateway backend worker; do \$compose_cmd build \$service || exit 1; done; \$compose_cmd up -d --no-build"

echo "Container status:"
run_remote "cd '${DEPLOY_DIR}' && set -a && . ./.env.production && set +a && export COMPOSE_FILE=deploy/docker-compose.prod.yml && if docker compose version >/dev/null 2>&1; then compose_cmd='docker compose'; elif command -v docker-compose >/dev/null 2>&1; then compose_cmd='docker-compose'; elif command -v docker-compose-v2 >/dev/null 2>&1; then compose_cmd='docker-compose-v2'; else echo 'Docker Compose is not installed. Install docker-compose-plugin, docker-compose-v2, or docker-compose.' >&2; exit 1; fi; \$compose_cmd ps"

# This server only serves API_DOMAIN; the landing (APP_DOMAIN) is on Cloudflare Pages.
# The certificate is named after API_DOMAIN and covers only it. (Before the move one
# cert named after APP_DOMAIN covered both; it can't renew once APP_DOMAIN no longer
# resolves here, so it is replaced below.)
API_CERT_DIR="/etc/letsencrypt/live/${API_DOMAIN}"
NGINX_SITE=/etc/nginx/sites-available/price-checker-bot.conf

# nginx_site_conf prints the full site config. With SSL (cert already issued) it
# includes the API_HTTPS_PORT server directly, so a deploy never passes through an HTTP-only
# intermediate state while a certificate exists. Nginx runtime variables ($host etc.)
# are backslash-escaped; everything else expands locally.
nginx_site_conf() {
  local ssl="$1" # "yes" once ${API_CERT_DIR} exists, else "no"
  if [[ "$ssl" == "yes" ]]; then
    cat <<NGINX
server {
    listen 80;
    listen [::]:80;
    server_name ${API_DOMAIN};

    location /.well-known/acme-challenge/ {
        root ${ACME_WEBROOT};
    }

    location / {
        return 301 https://\$host\$request_uri;
    }
}

server {
    listen ${API_HTTPS_PORT} ssl;
    listen [::]:${API_HTTPS_PORT} ssl;
    server_name ${API_DOMAIN};
    ssl_certificate ${API_CERT_DIR}/fullchain.pem;
    ssl_certificate_key ${API_CERT_DIR}/privkey.pem;
    include /etc/letsencrypt/options-ssl-nginx.conf;
    ssl_dhparam /etc/letsencrypt/ssl-dhparams.pem;

    location / {
        proxy_pass http://127.0.0.1:${BACKEND_HOST_PORT};
        proxy_http_version 1.1;
        proxy_set_header Host \$host;
        proxy_set_header X-Real-IP \$remote_addr;
        proxy_set_header X-Forwarded-For \$proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto \$scheme;
    }
}
NGINX
  else
    cat <<NGINX
server {
    listen 80;
    listen [::]:80;
    server_name ${API_DOMAIN};

    location /.well-known/acme-challenge/ {
        root ${ACME_WEBROOT};
    }

    location / {
        proxy_pass http://127.0.0.1:${BACKEND_HOST_PORT};
        proxy_http_version 1.1;
        proxy_set_header Host \$host;
        proxy_set_header X-Real-IP \$remote_addr;
        proxy_set_header X-Forwarded-For \$proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto \$scheme;
    }
}
NGINX
  fi
}

# Shell snippet (runs remotely) that activates /tmp/price-checker-bot.conf.new.
NGINX_ACTIVATE="mv /tmp/price-checker-bot.conf.new ${NGINX_SITE}
  ln -sf ${NGINX_SITE} /etc/nginx/sites-enabled/price-checker-bot.conf
  rm -f /etc/nginx/sites-enabled/default
  nginx -t
  systemctl reload nginx"

api_cert_exists() {
  run_remote "if [[ -f '${API_CERT_DIR}/fullchain.pem' ]]; then echo yes; else echo no; fi"
}

echo "Configuring nginx reverse proxy..."
run_remote "if ! command -v nginx >/dev/null 2>&1; then apt-get update && apt-get install -y nginx; fi"
CERT_EXISTS=$(api_cert_exists)

if [[ "${ENABLE_CERTBOT}" = "1" && "$CERT_EXISTS" != "yes" ]]; then
  echo "Issuing the ${API_DOMAIN} certificate with certbot..."
  # certbot answers the HTTP-01 challenge from ACME_WEBROOT, which nginx serves on
  # port 80 for API_DOMAIN. An existing site config always has that location; only a
  # fresh server gets the HTTP-only config first. Cloudflare's "Always Use HTTPS"
  # leaves /.well-known/acme-challenge/ alone, so the challenge reaches port 80.
  nginx_site_conf no | run_remote "mkdir -p '${ACME_WEBROOT}'
if [[ -f ${NGINX_SITE} ]]; then cat >/dev/null; else
  cat > /tmp/price-checker-bot.conf.new
  ${NGINX_ACTIVATE}
fi"
  run_remote "if ! command -v certbot >/dev/null 2>&1; then apt-get update && apt-get install -y certbot; fi
certbot certonly --webroot -w '${ACME_WEBROOT}' \
  --non-interactive \
  --agree-tos \
  --email '${CERTBOT_EMAIL}' \
  --cert-name '${API_DOMAIN}' \
  -d '${API_DOMAIN}' \
  --deploy-hook 'systemctl reload nginx'"
  CERT_EXISTS=$(api_cert_exists)
elif [[ "${ENABLE_CERTBOT}" = "1" ]]; then
  echo "Certificate already issued; certbot's renewal timer keeps it fresh."
else
  echo "Skipping certbot because ENABLE_CERTBOT=${ENABLE_CERTBOT}."
fi

# Install the config only when it actually changed, so routine deploys don't touch
# a working nginx at all.
nginx_site_conf "$CERT_EXISTS" | run_remote "cat > /tmp/price-checker-bot.conf.new
if cmp -s /tmp/price-checker-bot.conf.new ${NGINX_SITE}; then
  echo 'nginx config unchanged; skipping reload.'
  rm -f /tmp/price-checker-bot.conf.new
else
  ${NGINX_ACTIVATE}
fi"

# Drop the pre-Pages certificate that also covered APP_DOMAIN once nginx no longer
# uses it; otherwise its renewal fails twice a day.
if [[ "$CERT_EXISTS" == "yes" && "${APP_DOMAIN}" != "${API_DOMAIN}" ]]; then
  run_remote "if [[ -d '/etc/letsencrypt/live/${APP_DOMAIN}' ]] && ! grep -rqsF '/etc/letsencrypt/live/${APP_DOMAIN}/' /etc/nginx/; then
  echo 'Deleting the old ${APP_DOMAIN} certificate (landing moved to Cloudflare Pages)...'
  certbot delete --non-interactive --cert-name '${APP_DOMAIN}'
fi"
fi

echo "Done."
