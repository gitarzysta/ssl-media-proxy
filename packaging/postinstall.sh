#!/bin/sh
# Needs no settings, so a new install starts it; an upgrade restarts it if it was running.
if [ -d /run/systemd/system ]; then
  systemctl daemon-reload >/dev/null 2>&1 || true
  if [ "$1" = "2" ] || [ "$1" = "configure" -a -n "$2" ]; then
    systemctl try-restart ssl-media-proxy >/dev/null 2>&1 || true
  else
    systemctl enable --now ssl-media-proxy >/dev/null 2>&1 || true
  fi
fi
echo "ssl-media-proxy: port 8787 passes requests on over http, port 8788 over https."
echo "Options: /etc/ssl-media-proxy/ssl-media-proxy.env. Status page: http://THIS-MACHINE:8787/"
exit 0
