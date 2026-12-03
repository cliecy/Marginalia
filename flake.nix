{
  description = "Marginalia desktop application";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

  outputs = { nixpkgs, ... }:
    let
      releases = {
        x86_64-linux = {
          arch = "amd64";
          sha256 = "c8c6f67de74a13ec2ddceed357ff87123a16b42b0b59585d4c4b2f0920d2bcbd";
        };
        aarch64-linux = {
          arch = "arm64";
          sha256 = "8c41ccbb0c38eec4ceae5fb09f9d94af92ef7e84475315c531076250b6a6e500";
        };
      };
    in {
      packages = builtins.mapAttrs (system: release:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          marginalia = pkgs.stdenvNoCC.mkDerivation (final: {
            pname = "marginalia";
            version = "0.2.2";
            src = pkgs.fetchurl {
              url = "https://github.com/cliecy/Marginalia/releases/download/v${final.version}/marginalia-${final.version}-linux-${release.arch}.tar.gz";
              inherit (release) sha256;
            };
            sourceRoot = ".";
            nativeBuildInputs = [ pkgs.autoPatchelfHook pkgs.wrapGAppsHook3 ];
            buildInputs = [ pkgs.glibc pkgs.gtk3 pkgs.webkitgtk_4_1 ];
            installPhase = ''
              runHook preInstall
              install -Dm755 marginalia "$out/libexec/marginalia"
              install -Dm644 icon.png "$out/libexec/icon.png"
              install -Dm644 marginalia.desktop "$out/share/applications/marginalia.desktop"
              install -Dm644 marginalia.png "$out/share/icons/hicolor/1024x1024/apps/marginalia.png"
              mkdir -p "$out/bin"
              makeWrapper "$out/libexec/marginalia" "$out/bin/marginalia" \
                --prefix LD_LIBRARY_PATH : "${pkgs.lib.makeLibraryPath [ pkgs.gtk3 pkgs.webkitgtk_4_1 ]}" \
                --prefix PATH : "${pkgs.lib.makeBinPath [ pkgs.git pkgs.openssh pkgs.xdg-utils ]}"
              runHook postInstall
            '';
            meta.mainProgram = "marginalia";
          });
        in { inherit marginalia; default = marginalia; }
      ) releases;
    };
}
