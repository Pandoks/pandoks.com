#!/bin/sh

set -eu

cluster=$1
site=$2
shift 2

address=$(ip -j -4 addr show to "${site}" | jq -er '
  [.[] | .ifname as $dev | .addr_info[] | select(.local) | "\($dev) \(.local)"] |
  if length == 1 then .[0] else error("Expected one private address") end')
private_interface=${address% *}
node_ip=${address#* }

# NOTE: Flannel uses the first global IPv4 address, even with an explicit K3s node IP.
ip -j -4 addr show dev "${private_interface}" scope global | jq -e --arg ip "${node_ip}" '
  if .[0].addr_info[0].local == $ip then true else error("Flannel needs the primary private IP") end' > /dev/null

sed "s/@private/${private_interface}/g" /etc/nftables.conf > /etc/nftables.conf.new
mv /etc/nftables.conf.new /etc/nftables.conf
nft -f /etc/nftables.conf

network_file=$(networkctl --json=short status "${private_interface}" | jq -er .NetworkFile)
config="/etc/systemd/network/${network_file##*/}.d"
mkdir -p "${config}" /etc/systemd/networkd.conf.d
cat > /etc/systemd/networkd.conf.d/k3s.conf << END
[Network]
ManageForeignRoutes=no
ManageForeignRoutingPolicyRules=no
END
native=${site}
for link; do
  if [ "${link%,*}" != "${site}" ]; then native="${native} ${link%,*}"; fi
  cat << END
[Route]
Destination=${link%,*}
Gateway=${link#*,}
GatewayOnLink=yes
PreferredSource=${node_ip}
END
  if [ "${link%,*}" = "${site}" ]; then echo Metric=2048; fi
done > "${config}/k3s.conf"

{
  cat << END
[Match]
Name=lo
[Network]
KeepConfiguration=yes
[RoutingPolicyRule]
To=10.42.0.0/16
Priority=5200
FirewallMark=0x80000/0xff0000
Type=unreachable
[RoutingPolicyRule]
To=${cluster}
Priority=5260
Table=53
[RoutingPolicyRule]
To=${cluster}
Priority=5261
Type=unreachable
END
  for cidr in ${native}; do
    cat << END
[RoutingPolicyRule]
To=${cidr}
Priority=5100
Table=main
SuppressPrefixLength=$((${cidr#*/} - 1))
[RoutingPolicyRule]
To=${cidr}
Priority=5101
Type=unreachable
END
  done
} > /etc/systemd/network/01-k3s.network

cat > /etc/systemd/network/01-k3s-tailscale.network << END
[Match]
Name=tailscale0
[Link]
ActivationPolicy=manual
RequiredForOnline=no
[Network]
KeepConfiguration=yes
LinkLocalAddressing=no
IPv6AcceptRA=no
[Route]
Destination=${cluster}
PreferredSource=${node_ip}
Table=53
END
systemctl restart systemd-networkd
/usr/lib/systemd/systemd-networkd-wait-online --ipv4 --interface="${private_interface}"
