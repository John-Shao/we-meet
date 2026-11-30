#!/usr/bin/env bash
# Create the R0a workload PKI for the internal runtime listeners.
#
# Idempotent: existing CA or certificates are never overwritten. Partial,
# mismatched, expired, or registry-inconsistent state fails closed. Run as root on
# the Work host. Server certificates carry both a DNS SAN and the loopback IP
# because clients dial 127.0.0.1 while the Node parent verifies by IP.
set -euo pipefail

DIR=/etc/work/runtime-ca
OWNER=root
GROUP=work-control
# The defaults are the lifetimes the running host was minted with; a run with no environment set
# must keep producing exactly those. The knobs exist so rotation can be exercised, not to make a
# production lifetime change a flag flip.
LEAF_DAYS="${WORK_RUNTIME_LEAF_DAYS:-825}"
CA_DAYS="${WORK_RUNTIME_CA_DAYS:-3650}"

is_days() { [[ "$1" =~ ^[1-9][0-9]*$ ]]; }
if ! is_days "$LEAF_DAYS" || ! is_days "$CA_DAYS"; then
  echo "WORK_RUNTIME_LEAF_DAYS and WORK_RUNTIME_CA_DAYS must be positive whole days" >&2
  exit 1
fi
if (( LEAF_DAYS > CA_DAYS )); then
  echo "leaf lifetime ${LEAF_DAYS}d exceeds CA lifetime ${CA_DAYS}d: the chain would not validate" >&2
  exit 1
fi

if [[ "$(id -u)" -ne 0 ]]; then
  echo "run as root" >&2
  exit 1
fi
if ! getent group "$GROUP" >/dev/null; then
  echo "group $GROUP is missing; create the service account first" >&2
  exit 1
fi

umask 077
mkdir -p "$DIR"
chown "$OWNER:$GROUP" "$DIR"
chmod 750 "$DIR"

if [[ ! -f "$DIR/ca.key" ]]; then
  if [[ -f "$DIR/ca.crt" ]]; then
    echo "refusing to replace CA certificate without its private key" >&2
    exit 1
  fi
  openssl ecparam -genkey -name prime256v1 -out "$DIR/ca.key"
  openssl req -x509 -new -key "$DIR/ca.key" -sha256 -days "$CA_DAYS" \
    -subj "/CN=work-runtime-ca" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -out "$DIR/ca.crt"
elif [[ ! -f "$DIR/ca.crt" ]]; then
  echo "refusing to mint a new CA while the previous CA certificate is missing" >&2
  exit 1
fi
chmod 600 "$DIR/ca.key"
chmod 644 "$DIR/ca.crt"

key_matches_cert() {
  local key="$1" cert="$2" key_pub cert_pub
  key_pub="$(openssl pkey -in "$key" -passin pass: -pubout -outform DER 2>/dev/null | sha256sum | cut -d' ' -f1)" || return 1
  cert_pub="$(openssl x509 -in "$cert" -pubkey -noout 2>/dev/null | openssl pkey -pubin -outform DER 2>/dev/null | sha256sum | cut -d' ' -f1)" || return 1
  [[ -n "$key_pub" && "$key_pub" == "$cert_pub" ]]
}

verify_leaf() {
  local name="$1" purpose="$2"
  if ! key_matches_cert "$DIR/$name.key" "$DIR/$name.crt"; then
    echo "$name private key does not match its certificate" >&2
    return 1
  fi
  if ! openssl x509 -in "$DIR/$name.crt" -checkend 0 -noout >/dev/null; then
    echo "$name certificate is expired or unreadable" >&2
    return 1
  fi
  if ! openssl verify -CAfile "$DIR/ca.crt" -purpose "$purpose" "$DIR/$name.crt" >/dev/null; then
    echo "$name certificate is not valid for $purpose under the current CA" >&2
    return 1
  fi
}

if ! key_matches_cert "$DIR/ca.key" "$DIR/ca.crt"; then
  echo "CA private key does not match the CA certificate" >&2
  exit 1
fi
ca_subject="$(openssl x509 -in "$DIR/ca.crt" -noout -subject -nameopt RFC2253)"
ca_issuer="$(openssl x509 -in "$DIR/ca.crt" -noout -issuer -nameopt RFC2253)"
if [[ "${ca_subject#subject=}" != "${ca_issuer#issuer=}" ]] ||
   ! openssl x509 -in "$DIR/ca.crt" -noout -ext basicConstraints 2>/dev/null | grep 'CA:TRUE' >/dev/null ||
   ! openssl verify -CAfile "$DIR/ca.crt" "$DIR/ca.crt" >/dev/null; then
  echo "existing CA certificate is not a valid self-signed CA" >&2
  exit 1
fi

issue() {
  local name="$1" kind="$2" san="${3:-}" purpose ext
  if [[ -f "$DIR/$name.key" && -f "$DIR/$name.crt" ]]; then
    if [[ "$kind" == "server" ]]; then purpose=sslserver; else purpose=sslclient; fi
    verify_leaf "$name" "$purpose" || exit 1
    echo "keep $name"
    return
  fi
  if [[ -f "$DIR/$name.key" || -f "$DIR/$name.crt" ]]; then
    echo "refusing to replace partial $name key/certificate pair" >&2
    exit 1
  fi
  openssl ecparam -genkey -name prime256v1 -out "$DIR/$name.key"
  openssl req -new -key "$DIR/$name.key" -subj "/CN=$name" -out "$DIR/$name.csr"
  ext="$(mktemp)"
  if [[ "$kind" == "server" ]]; then
    printf 'basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth\nsubjectAltName=%s\n' "$san" >"$ext"
  else
    printf 'basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=clientAuth\n' >"$ext"
  fi
  openssl x509 -req -in "$DIR/$name.csr" -CA "$DIR/ca.crt" -CAkey "$DIR/ca.key" \
    -CAcreateserial -days "$LEAF_DAYS" -sha256 -extfile "$ext" -out "$DIR/$name.crt"
  rm -f "$ext" "$DIR/$name.csr"
  chmod 600 "$DIR/$name.key"
  chmod 644 "$DIR/$name.crt"
  if [[ "$kind" == "server" ]]; then purpose=sslserver; else purpose=sslclient; fi
  verify_leaf "$name" "$purpose" || exit 1
  echo "issued $name ($kind)"
}

if [[ -f "$DIR/workloads.json" ]] &&
   [[ ! -f "$DIR/work-parent.key" || ! -f "$DIR/work-parent.crt" ||
      ! -f "$DIR/work-egress-client.key" || ! -f "$DIR/work-egress-client.crt" ]]; then
  echo "refusing to regenerate registry-bound workloads while workloads.json already exists" >&2
  exit 1
fi

issue work-authz server "DNS:work-authz,IP:127.0.0.1"
issue work-content-proxy server "DNS:work-content-proxy,IP:127.0.0.1"
issue work-egress server "DNS:work-egress,IP:127.0.0.1"
issue work-runtime server "DNS:work-runtime,IP:127.0.0.1"
issue work-parent client
issue work-egress-client client
issue work-go-worker client

fingerprint() {
  openssl x509 -in "$DIR/$1.crt" -outform der | sha256sum | cut -d' ' -f1
}

if [[ ! -f "$DIR/workloads.json" ]]; then
  cat >"$DIR/workloads.json" <<JSON
{"workloads":[
  {"fingerprint":"$(fingerprint work-parent)","kind":"runtime_parent","workload_id":"work-parent-1"},
  {"fingerprint":"$(fingerprint work-egress-client)","kind":"egress","workload_id":"work-egress-1"}
]}
JSON
else
  expected_registry="$(mktemp)"
  cat >"$expected_registry" <<JSON
{"workloads":[
  {"fingerprint":"$(fingerprint work-parent)","kind":"runtime_parent","workload_id":"work-parent-1"},
  {"fingerprint":"$(fingerprint work-egress-client)","kind":"egress","workload_id":"work-egress-1"}
]}
JSON
  if ! cmp -s "$expected_registry" "$DIR/workloads.json"; then
    rm -f "$expected_registry"
    echo "workload registry does not match the current leaf certificates" >&2
    exit 1
  fi
  rm -f "$expected_registry"
fi

chown "$OWNER:$GROUP" "$DIR"/*.key "$DIR"/*.crt "$DIR/workloads.json" 2>/dev/null || true
# ca.key stays 600 root-only (set above): a blanket 640 on *.key would hand the CA
# private key to every work-control service, letting any of them mint certificates.
find "$DIR" -name '*.key' ! -name 'ca.key' -exec chmod 640 {} +
chmod 640 "$DIR/workloads.json"

echo
echo "workload registry: $DIR/workloads.json"
echo "configured lifetimes: leaf ${LEAF_DAYS}d, ca ${CA_DAYS}d (existing certificates are kept, not renewed)"
echo "parent fingerprint: $(fingerprint work-parent)"
echo "egress fingerprint:  $(fingerprint work-egress-client)"
