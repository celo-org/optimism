{
  # Dev shell for running the Espresso e2e tests (.github/workflows/espresso-e2e-tests.yaml)
  # locally without mise:
  #
  #   nix develop            # or: nix develop -c <cmd>
  #   just build-contracts   # or, to skip forge fmt: cd packages/contracts-bedrock && just forge-build
  #   gotestsum --format testname -- -timeout 45m -p 1 -count 1 \
  #     -run 'TestBatcherSwitching|TestFallbackMechanismIntegrationTestChannelNotClosed|TestEspressoEnforcementHardfork|TestE2eDevnetWithEspressoDegradedLiveness' \
  #     ./espresso/environment/...
  #
  # Notes:
  # - In a git repo, flakes only see tracked files — `git add flake.nix flake.lock`
  #   is required for `nix develop` to work.
  # - forge is pinned to the official release binaries of the version mise.toml pins
  #   for CI (1.8.3 on celo-rebase-20); keep the two in sync.
  # - yq and zip build op-core/superchain/bundle/superchain-configs.zip
  #   (`just build-superchain-go`), which every Go package reaching op-deployer embeds.
  # - forge downloads the solc versions resolved from foundry.toml on first build
  #   (needs network).
  description = "Toolchain for celo-org/optimism Espresso e2e tests";

  inputs = {
    # Pinned nixos-unstable (2026-08): go 1.26.5, just 1.57.0, gotestsum 1.13.0.
    # mise.toml pins go 1.26.4; go 1.26.5 satisfies the go.mod toolchain directive.
    nixpkgs.url = "github:NixOS/nixpkgs/e72e4f299401a3689d4b3d5fc6496b11db7064eb";
  };

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin" ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});

      # Official foundry release binaries. The alpine builds are static musl
      # binaries, so they run unpatched from the nix store on any Linux.
      foundryVersion = "1.8.3";
      foundryAssets = {
        x86_64-linux = { asset = "alpine_amd64"; hash = "sha256-cqDozgacUGVafX2TkImkLiQt6/uQIzmyZWHdPodX1sA="; };
        aarch64-linux = { asset = "alpine_arm64"; hash = "sha256-5Iv0ZodKloSk91zmtuuOBoCDtxOK7Fl8f1toEO1GIBA="; };
        x86_64-darwin = { asset = "darwin_amd64"; hash = "sha256-G0aSKWgbMePGagcTKBG5lGCyh0oKSN47KVACNEVPR7g="; };
        aarch64-darwin = { asset = "darwin_arm64"; hash = "sha256-Vi+cL5CU5RLx78HgBced52QsJ//B5+nc+OMbqlRXfW4="; };
      };
      foundryFor = pkgs:
        let a = foundryAssets.${pkgs.stdenv.hostPlatform.system};
        in pkgs.stdenvNoCC.mkDerivation {
          pname = "foundry-bin";
          version = foundryVersion;
          src = pkgs.fetchurl {
            url = "https://github.com/foundry-rs/foundry/releases/download/v${foundryVersion}/foundry_v${foundryVersion}_${a.asset}.tar.gz";
            hash = a.hash;
          };
          sourceRoot = ".";
          dontBuild = true;
          installPhase = ''
            mkdir -p $out/bin
            install -m755 forge cast anvil chisel $out/bin/
          '';
        };
    in
    {
      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = with pkgs; [
            go_1_26
            just
            (foundryFor pkgs)
            gotestsum
            git
            yq-go
            zip
          ];
        };
      });
    };
}
