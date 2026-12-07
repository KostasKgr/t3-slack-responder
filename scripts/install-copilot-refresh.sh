#!/usr/bin/env bash
# Installs and enables the systemd user service and timer that periodically
# refresh the OpenShell `copilot-inference` provider's GitHub Copilot token.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo"

service_name=copilot-token-refresh.service
timer_name=copilot-token-refresh.timer
unit_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"

require_user_systemd() {
	if ! command -v systemctl >/dev/null || ! systemctl --user show-environment >/dev/null 2>&1; then
		echo "No systemd user manager is available" >&2
		return 1
	fi
}

check_linger() {
	local user
	user=$(id -un)
	if [[ $(loginctl show-user "$user" -p Linger --value 2>/dev/null || true) != yes ]]; then
		echo "Lingering is off, so the timer will not run on boot or survive logout; turn it on with: loginctl enable-linger $user" >&2
	fi
}

render_unit() {
	local template="$1" dest="$2"
	local escaped_repo tmp
	escaped_repo=$(printf '%s\n' "$repo" | sed 's/[&|\\]/\\&/g')
	tmp=$(mktemp "$unit_dir/.$(basename "$dest").XXXXXX")
	trap 'rm -f "$tmp"' RETURN
	sed "s|@WORKDIR@|$escaped_repo|g" "$template" >"$tmp"

	if ! cmp -s "$tmp" "$dest" 2>/dev/null; then
		mv "$tmp" "$dest"
		trap - RETURN
		return 0
	fi
	rm -f "$tmp"
	trap - RETURN
	return 1
}

install_timer() {
	require_user_systemd
	mkdir -p "$unit_dir"

	local changed=0
	if render_unit "$repo/systemd/$service_name.in" "$unit_dir/$service_name"; then
		changed=1
	fi
	if render_unit "$repo/systemd/$timer_name.in" "$unit_dir/$timer_name"; then
		changed=1
	fi

	systemctl --user daemon-reload
	systemctl --user enable --now "$timer_name" >/dev/null
	check_linger

	if ((changed)); then
		echo "Installed and enabled $unit_dir/$service_name and $unit_dir/$timer_name"
	else
		echo "Units $service_name and $timer_name are up to date and enabled"
	fi
}

run_now() {
	require_user_systemd
	systemctl --user start "$service_name"
	journalctl --user -u "$service_name" -n 5 --no-pager
}

case "${1:-install}" in
install) install_timer ;;
run) run_now ;;
*)
	echo "usage: $0 install|run" >&2
	exit 2
	;;
esac
