{
  description = "Marginalia desktop application";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

  outputs = { nixpkgs, ... }:
    let
      config = builtins.fromJSON (builtins.readFile ./mygo.json);
    in {
      packages = nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ] (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          nodeModules = pkgs.importNpmLock.buildNodeModules {
            npmRoot = ./frontend;
            inherit (pkgs) nodejs;
          };
          runtimeLibs = with pkgs; [ glib gtk3 webkitgtk_4_1 gdk-pixbuf cairo libsoup_3 ];
          marginalia = pkgs.buildGo127Module {
            pname = "marginalia";
            inherit (config) version;
            src = ./.;
            vendorHash = "sha256-TBEJwqm/EO9F/3y1GD5GEnOwseL8y16KYF1YroQOiv4=";
            nativeBuildInputs = [ pkgs.nodejs pkgs.wrapGAppsHook3 ];
            buildInputs = runtimeLibs ++ [ pkgs.gsettings-desktop-schemas ];
            buildPhase = ''
              runHook preBuild
              cp -r ${nodeModules}/node_modules frontend/
              chmod -R u+w frontend/node_modules
              go tool mygo build
              runHook postBuild
            '';
            nativeCheckInputs = [ pkgs.git ];
            checkPhase = ''
              runHook preCheck
              export GOFLAGS="''${GOFLAGS//-trimpath/}"
              go test ./...
              runHook postCheck
            '';
            dontWrapGApps = true;
            installPhase = ''
              runHook preInstall
              pushd build/linux-${pkgs.stdenv.hostPlatform.go.GOARCH}
              install -Dm755 marginalia "$out/libexec/marginalia"
              install -Dm644 icon.png "$out/libexec/icon.png"
              install -Dm644 marginalia.desktop "$out/share/applications/marginalia.desktop"
              install -Dm644 marginalia.png "$out/share/icons/hicolor/1024x1024/apps/marginalia.png"
              popd
              runHook postInstall
            '';
            preFixup = ''
              mkdir -p "$out/bin"
              makeWrapper "$out/libexec/marginalia" "$out/bin/marginalia" \
                "''${gappsWrapperArgs[@]}" \
                --prefix LD_LIBRARY_PATH : "${pkgs.lib.makeLibraryPath runtimeLibs}" \
                --prefix PATH : "${pkgs.lib.makeBinPath [ pkgs.git pkgs.openssh pkgs.xdg-utils ]}"
            '';
            meta.mainProgram = "marginalia";
          };
        in { inherit marginalia; default = marginalia; }
      );
    };
}
