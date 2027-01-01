#!/usr/bin/sh
#
# Installs machine-config-daemon on an AIX node as the "mcd" SRC subsystem and
# starts it at boot from /etc/inittab. Run as root on the AIX node.
#
#   install-mcd.sh -b ./machine-config-daemon -k ./kubeconfig -c RENDERED_CONFIG [-n NODE_NAME] [-- EXTRA_DAEMON_ARGS]
#   install-mcd.sh -u
#
#   -b  machine-config-daemon binary built with `make machine-config-daemon-aix`
#   -k  kubeconfig for the machine-config-daemon service account
#       (create it with hack/aix/mcd-kubeconfig.sh)
#   -c  name of the rendered MachineConfig that the daemon applies first, as
#       printed by: oc get mcp aix -o jsonpath='{.spec.configuration.name}'
#       Needed on a new node only. (On RHCOS the machine-config-server provides
#       this name.)
#   -n  Kubernetes node name (default: the hostname in lower case, as the
#       kubelet registers it)
#   -u  uninstall instead
#
# Install the kubelet first: the daemon changes its Node object with the
# kubelet's credentials. The script creates the user and group "core", with no
# valid password, if they do not exist; MachineConfigs set SSH keys for it.
#
# Everything after "--" is appended to the daemon arguments, for example
# "-- --kubelet-healthz-enabled=false" on a test node without a kubelet.
set -eu

BIN_DIR=/opt/openshift/bin
BIN=$BIN_DIR/machine-config-daemon
CONF_DIR=/etc/machine-config-daemon
KUBECONFIG_PATH=$CONF_DIR/kubeconfig
NODE_KUBECONFIG=/var/lib/kubelet/kubeconfig
ANNOTATIONS=$CONF_DIR/node-annotations.json
LOG=/var/log/machine-config-daemon.log
SUBSYS=mcd
GROUP=kubernetes
# Seconds to stop in before it is killed: 10 minutes for an update in progress,
# the same grace period as the Linux MCD pod.
STOP_TIMEOUT=600

binary=""
kubeconfig=""
config=""
node=$(hostname | tr '[:upper:]' '[:lower:]')
uninstall=0
while getopts "b:k:c:n:u" opt; do
	case $opt in
	b) binary=$OPTARG ;;
	k) kubeconfig=$OPTARG ;;
	c) config=$OPTARG ;;
	n) node=$OPTARG ;;
	u) uninstall=1 ;;
	*) sed -n '3,28p' "$0"; exit 2 ;;
	esac
done
shift $((OPTIND - 1))
[ "${1:-}" = "--" ] && shift
# "$*" without arguments is an error under set -u in AIX's ksh.
extra=""
[ $# -eq 0 ] || extra="$*"

if [ "$(uname -s)" != "AIX" ]; then
	echo "this script must run on the AIX node" >&2
	exit 1
fi

# Stop and delete the subsystem. rmssys accepts one that is still stopping, but
# then SRC does not start its successor (and startsrc exits with 0), so wait.
remove_subsystem() {
	lssrc -s $SUBSYS >/dev/null 2>&1 || return 0
	stopsrc -s $SUBSYS >/dev/null 2>&1 || true
	i=0
	until lssrc -s $SUBSYS | grep inoperative >/dev/null; do
		[ $i -eq $STOP_TIMEOUT ] && stopsrc -f -s $SUBSYS >/dev/null 2>&1
		[ $i -lt $((STOP_TIMEOUT + 30)) ] || { echo "$SUBSYS does not stop" >&2; exit 1; }
		sleep 1
		i=$((i + 1))
	done
	rmssys -s $SUBSYS
}

start_subsystem() {
	startsrc -s $SUBSYS
	sleep 3
	lssrc -s $SUBSYS
	lssrc -s $SUBSYS | grep active >/dev/null || { echo "$SUBSYS did not stay up; see $LOG" >&2; exit 1; }
}

if [ $uninstall -eq 1 ]; then
	rmitab $SUBSYS >/dev/null 2>&1 || true
	remove_subsystem
	echo "removed SRC subsystem $SUBSYS and its inittab entry (binary and $CONF_DIR left in place)"
	exit 0
fi

[ -n "$binary" ] && [ -n "$kubeconfig" ] || { echo "-b and -k are required" >&2; exit 2; }
if [ -n "$config" ]; then
	case $config in
	*[!a-z0-9.-]*) bad=1 ;;
	rendered-?*) bad=0 ;;
	*) bad=1 ;;
	esac
	[ $bad -eq 0 ] || { echo "-c $config: not the name of a rendered MachineConfig (rendered-...)" >&2; exit 2; }
	# The daemon leaves the empty config there if applying the first one fails.
	[ ! -f $CONF_DIR/currentconfig ] || grep '"mco-empty-mc"' $CONF_DIR/currentconfig >/dev/null || { echo "-c is for new nodes; this one already has a config ($CONF_DIR/currentconfig)" >&2; exit 2; }
elif [ ! -f $CONF_DIR/currentconfig ] && [ ! -f $ANNOTATIONS ] && [ ! -f $CONF_DIR/node-annotation.json.bak ]; then
	echo "-c is required on a new node; get the name with:" >&2
	echo "  oc get mcp aix -o jsonpath='{.spec.configuration.name}'" >&2
	exit 2
fi
[ -f $NODE_KUBECONFIG ] || { echo "$NODE_KUBECONFIG does not exist; install the kubelet and approve its certificate first" >&2; exit 1; }

lsgroup core >/dev/null 2>&1 || mkgroup core
lsuser core >/dev/null 2>&1 || mkuser pgrp=core home=/home/core core

mkdir -p $BIN_DIR $CONF_DIR
if [ -n "$config" ]; then
	# What the machine-config-server writes on RHCOS. There the config has been
	# applied at this point (state Done); here the daemon still has to.
	cat >$ANNOTATIONS <<EOF
{"machineconfiguration.openshift.io/currentConfig":"$config","machineconfiguration.openshift.io/desiredConfig":"$config","machineconfiguration.openshift.io/state":"Working"}
EOF
fi
cp "$binary" $BIN.new
chmod 0755 $BIN.new
mv $BIN.new $BIN
cp "$kubeconfig" $KUBECONFIG_PATH
chmod 0600 $KUBECONFIG_PATH

args="start --node-name=$node --kubeconfig=$KUBECONFIG_PATH --v=2"
[ -n "$extra" ] && args="$args $extra"

# (Re)define the subsystem:
#   -S -n 15 -f 9   signal communication: SIGTERM to stop, SIGKILL to force
#   -w              give an update in progress 10 minutes before SIGKILL
#   -R              restart the daemon if it exits abnormally
#   -Q              single instance
remove_subsystem
mkssys -s $SUBSYS -G $GROUP -p $BIN -a "$args" -u 0 \
	-S -n 15 -f 9 -w $STOP_TIMEOUT -R -Q \
	-i /dev/null -o $LOG -e $LOG

# Start at boot once TCP/IP is up (the daemon needs the API server).
entry="$SUBSYS:2:once:/usr/bin/startsrc -s $SUBSYS >/dev/console 2>&1"
if lsitab $SUBSYS >/dev/null 2>&1; then
	chitab "$entry"
else
	mkitab -i rctcpip "$entry"
fi

start_subsystem
echo "machine-config-daemon installed; logs: $LOG"
