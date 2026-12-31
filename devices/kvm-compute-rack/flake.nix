{
  description = "Compute rack console (GL-RM1PE)";

  inputs.kvmkit.url = "github:kelchm/kvmkit";

  outputs = { kvmkit, ... }:
    let
      rack = modules: kvmkit.lib.mkGlRm1pe {
        extraModules = [ ./configuration.nix ] ++ modules;
      };
    in {
      packages.aarch64-linux = {
        image = (rack [ ]).image;
        image-next = (rack [ ./switch.nix ]).image;
        image-monitored = (rack [ ./collector.nix ]).image;
      };
    };
}
