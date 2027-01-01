#!/usr/bin/env bash
set -euo pipefail

SLIM=0
INSTALL=0
OUT_DIR="dist"

for arg in "$@"; do
  case "$arg" in
    --slim) SLIM=1 ;;
    --install) INSTALL=1 ;;
    *)
      echo "Unknown option: $arg" >&2
      echo "Usage: $0 [--slim] [--install]" >&2
      exit 2
      ;;
  esac
done

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

export CGO_ENABLED=0

ARGS=(build -trimpath)
if [[ "$SLIM" -eq 1 ]]; then
  OMIT_TAGS=(
    ts_omit_ace ts_omit_acme ts_omit_advertiseexitnode ts_omit_advertiseroutes
    ts_omit_androidbin ts_omit_androiddns ts_omit_appconnectors ts_omit_aws
    ts_omit_bird ts_omit_captiveportal ts_omit_capture ts_omit_cliconndiag
    ts_omit_clientmetrics ts_omit_clientupdate ts_omit_cloud ts_omit_colorable
    ts_omit_completion ts_omit_completion_scripts ts_omit_conn25 ts_omit_dbus
    ts_omit_debug ts_omit_debugeventbus ts_omit_debugportmapper ts_omit_desktop_sessions
    ts_omit_doctor ts_omit_drive ts_omit_favorites ts_omit_flashappliance
    ts_omit_hujsonconf ts_omit_identityfederation ts_omit_iptables ts_omit_kube
    ts_omit_linkspeed ts_omit_linuxdnsfight ts_omit_listenrawdisco ts_omit_logtail
    ts_omit_netlog ts_omit_networkmanager ts_omit_oauthkey ts_omit_osrouter
    ts_omit_portlist ts_omit_posture ts_omit_qrcodes ts_omit_relayserver
    ts_omit_remoteconfig ts_omit_resolved ts_omit_runtimemetrics ts_omit_sdnotify
    ts_omit_serve ts_omit_serviceclientprefs ts_omit_ssh ts_omit_synology
    ts_omit_syslog ts_omit_syspolicy ts_omit_systray ts_omit_taildrop
    ts_omit_tailnetlock ts_omit_tap ts_omit_tpm ts_omit_tundevstats
    ts_omit_unixsocketidentity ts_omit_usermetrics ts_omit_wakeonlan ts_omit_webclient
  )
  TAGS_CSV="$(IFS=,; echo "${OMIT_TAGS[*]}")"
  ARGS+=(-tags "$TAGS_CSV" -ldflags="-s -w")
fi

if [[ "$INSTALL" -eq 1 ]]; then
  mkdir -p "$HOME/.local/bin"
  TARGET="$HOME/.local/bin/taildock"
else
  mkdir -p "$REPO_ROOT/$OUT_DIR"
  TARGET="$REPO_ROOT/$OUT_DIR/taildock"
fi

ARGS+=(-o "$TARGET" ./cmd/taildock)

echo "Building taildock -> $TARGET"
go "${ARGS[@]}"
ls -lh "$TARGET"
