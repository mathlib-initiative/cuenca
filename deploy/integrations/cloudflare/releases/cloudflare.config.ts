export default {
  worker: {
    name: "example-cuenca-releases",
    entrypoint: "reader.js",
    compatibilityDate: "2026-11-25",
    observability: { enabled: true },
    domains: ["releases.example.org"],
    env: {
      RELEASE_PREFIX: { type: "text", value: "releases/cuenca/" },
      RELEASES: { type: "r2", name: "example-private-releases" }
    }
  }
};
