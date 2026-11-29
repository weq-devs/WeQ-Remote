package androidnet

import "tailscale.com/net/netmon"

func init() {
	updateDefaultRoute = func(interfaceName, gateway string) {
		netmon.UpdateLastKnownDefaultRouteInterface(interfaceName)
		netmon.UpdateLastKnownDefaultGateway(gateway)
	}
}
