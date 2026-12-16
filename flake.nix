{
  description = "GhostDesk: Single-binary 24/7 internal AI agent workforce paired with Ghostbook";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs = {
    self,
    nixpkgs,
  }: let
    supportedSystems = ["x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin"];
    forEachSupportedSystem = f:
      nixpkgs.lib.genAttrs supportedSystems (system:
        f {
          pkgs = import nixpkgs {inherit system;};
          inherit system;
        });
    version = "0.1.0";
  in {
    devShells = forEachSupportedSystem ({pkgs, ...}: {
      default = pkgs.mkShell {
        packages = with pkgs; [
          go
          go-tools
          go-task
          git
          sqlite
        ];
      };
    });

    packages = forEachSupportedSystem ({pkgs, ...}: let
      ghostdesk = pkgs.buildGoModule {
        pname = "ghostdesk";
        inherit version;
        src = ./.;
        vendorHash = null;

        env = {
          CGO_ENABLED = "0";
        };

        subPackages = ["cmd/ghostdesk"];

        ldflags = [
          "-s"
          "-w"
          "-X main.BuildVersion=v${version}"
        ];

        meta = {
          description = "Single-binary internal AI agent workforce paired with Ghostbook";
          homepage = "https://github.com/wjkoh/ghostdesk";
          mainProgram = "ghostdesk";
          platforms = supportedSystems;
        };
      };
    in {
      default = ghostdesk;
      inherit ghostdesk;
    });
  };
}
