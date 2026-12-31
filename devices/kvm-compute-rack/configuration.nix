{ config, lib, pkgs, ... }:
let
  host = "kvm-compute-rack";
  domain = "home.kelch.io";
  fqdn = "${host}.${domain}";
  rackNetwork = pkgs.writeText "rack-ethernet.network" ''
    [Match]
    Name=end0
    [Network]
    DHCP=no
    IPv6AcceptRA=no
    LinkLocalAddressing=ipv6
    Address=10.32.20.10/24
    Gateway=10.32.20.1
    DNS=10.32.20.1
  '';
in {
  networking.hostName = host;
  networking.domain = domain;
  networking.useDHCP = false;
  networking.useNetworkd = true;
  systemd.network.networks."20-bench" = {
    matchConfig.Name = "end0";
    networkConfig = {
      DHCP = "no";
      IPv6AcceptRA = false;
      LinkLocalAddressing = "ipv6";
    };
    addresses = [ { Address = "169.254.176.6/16"; Scope = "link"; } ];
  };

  # networkd uses the first match. Only the marker comes from persistent state.
  systemd.services.kvmkit-rack-address = {
    description = "Select the rack network before networkd starts";
    wantedBy = [ "network-pre.target" ];
    before = [ "network-pre.target" "systemd-networkd.service" ];
    after = [ "persist.mount" ];
    unitConfig = {
      DefaultDependencies = false;
      ConditionPathExists = "/persist/kvmkit/rack-active";
    };
    serviceConfig = {
      Type = "oneshot";
      RemainAfterExit = true;
      ExecStart = "${pkgs.coreutils}/bin/install -Dm0644 ${rackNetwork} /run/systemd/network/10-rack.network";
    };
  };

  kvmkit.appliance.buildEpoch = 1798675200;
  services.kvmkit.switch = {
    kind = "hid-hotkey";
    ports = [
      { port = 1; name = "pve-sbx-1"; }
      { port = 2; name = "pve-sbx-2"; }
      { port = 3; name = "pve-sbx-3"; }
      { port = 4; name = "k8s-prod-1"; }
      { port = 5; name = "k8s-prod-2"; }
      { port = 6; name = "k8s-prod-3"; }
      { port = 7; name = "spark-1"; }
      { port = 8; name = "spark-2"; }
    ];
    hotkeyPrefix = [ "ControlLeft" "ControlLeft" ];
    keyHoldMs = 75;
    interKeyMs = 250;
    observeTimeoutMs = lib.mkDefault 3500;
  };

  kvmkit.features = {
    vpnNetbird = { enable = true; trustInterface = false; };
    acme = {
      enable = true;
      domain = fqdn;
      dnsProvider = "cloudflare";
      email = "";
      environmentFile = "/persist/kvmkit/acme.env";
    };
    metrics = { enable = true; listenAddr = "127.0.0.1:9100"; };
  };
  services.netbird.clients.kvmkit.config.DisableDNS = true;
  systemd.services.netbird.after = [ "systemd-tmpfiles-setup.service" ];

  # DNS-01 with no account contact. Skip ordering on an unprovisioned unit.
  security.acme.defaults.email = lib.mkForce null;
  security.acme.certs.${fqdn}.dnsResolver = "1.1.1.1:53";
  systemd.services."acme-order-renew-${fqdn}".unitConfig.ConditionPathExists =
    config.kvmkit.features.acme.environmentFile;
}
