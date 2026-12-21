final: prev:
{
  # Newer than the nixpkgs release. Its go.mod needs go >= 1.26.4.
  dapr-cli = prev.dapr-cli.override {
    buildGoModule = fnOrAttrs:
      let
        wrapFn = finalAttrs:
          let
            orig = if builtins.isFunction fnOrAttrs then fnOrAttrs finalAttrs else fnOrAttrs;
          in orig // rec {
            version = "1.19.1";
            src = prev.fetchFromGitHub {
              owner = "dapr";
              repo = "cli";
              rev = "v${version}";
              sha256 = "sha256-toNZAdqESKohgrKkjhfx7qAwseJsYBgSyQZIT/1kNG4=";
            };
            vendorHash = "sha256-8zF+NXuSqypv52Eyy4QRcyLM60EiyVj9FLl6ky8PXWI=";
            ldflags = [
              "-X main.version=${version}"
              "-X main.apiVersion=1.0"
              "-X github.com/dapr/cli/pkg/standalone.gitcommit=${src.rev}"
              "-X github.com/dapr/cli/pkg/standalone.gitversion=${version}"
            ];
          };
      in prev.buildGo126Module wrapFn;
  };
}
