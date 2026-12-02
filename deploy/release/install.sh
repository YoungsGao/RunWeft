#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"

if [[ $# -ne 1 ]]; then
  echo "Usage: bash install.sh <public-hostname|--local>" >&2
  exit 2
fi
domain=$1
if [[ $domain == --local ]]; then
  domain=
elif [[ ! $domain =~ ^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$ || ${#domain} -gt 253 ]]; then
  echo "Use a DNS hostname, for example runweft.example.com." >&2
  exit 2
fi
domain=${domain,,}
version=$(cat VERSION)
arch=$(cat ARCHITECTURE)
engine=$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')
if [[ $engine != "linux/$arch" ]]; then
  echo "This bundle requires linux/$arch. The Docker engine is $engine." >&2
  exit 1
fi

if [[ -e .env ]]; then
  if ! grep -qxF "AA_DOMAIN=$domain" .env || ! grep -qxF "AA_SERVER_IMAGE=runweft:$version" .env; then
    echo "The existing .env uses a different hostname or version. Review it before running install again." >&2
    exit 1
  fi
else
  (umask 077; set -o noclobber
    {
      printf 'AA_DOMAIN=%s\n' "$domain"
      printf 'AA_PUBLIC_ORIGIN=%s\n' "${domain:+https://$domain}"
      printf 'AA_SERVER_IMAGE=runweft:%s\n' "$version"
      printf 'AA_REGISTRATION_OPEN=false\n'
    } > .env
  )
fi

bash runweft.sh config --quiet
python3 scripts/lab/init-secrets.py
docker load --input runweft-image.tar
bash runweft.sh up -d --no-build --wait --wait-timeout 180
if [[ -n $domain ]]; then
  printf 'Open https://%s to create the first account. Read the setup code with: cat .secrets/setup_token\n' "$domain"
else
  printf 'Open http://127.0.0.1:8080 to create the first account. Read the setup code with: cat .secrets/setup_token\n'
fi
