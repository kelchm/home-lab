{ pkgs, ... }:
let
  token = "/persist/kvmkit/metrics-token";
in {
  # Optional telemetry must never hold up network configuration or console access.
  systemd.services.kvmkit-collector = {
    description = "Send local console health to metrics-ingest";
    wantedBy = [ "multi-user.target" ];
    after = [ "persist.mount" ];
    unitConfig.ConditionFileNotEmpty = token;
    serviceConfig = {
      DynamicUser = true;
      LoadCredential = "token:${token}";
      RuntimeDirectory = "kvmkit-collector";
      MemoryMax = "96M";
      Restart = "on-failure";
      RestartSec = "30s";
      ExecStart = builtins.concatStringsSep " " [
        "${pkgs.vmagent}/bin/vmagent"
        "-httpListenAddr=127.0.0.1:8429"
        "-promscrape.config=${./scrape.yaml}"
        "-remoteWrite.url=https://metrics-ingest.home.kelch.io/api/v1/write"
        "-remoteWrite.bearerTokenFile=%d/token"
        "-remoteWrite.tmpDataPath=%t/kvmkit-collector"
        "-remoteWrite.disableOnDiskQueue"
      ];
    };
  };
}
