# Chromium and what drives it, for make ui-test. The two are of one version, or the browser is not found.
FROM mcr.microsoft.com/playwright:v1.66.1-noble@sha256:6e51ecafc37cbc4a35e851b5610767561f89e7f0de7d2e91032b74a24f854199
ADD --checksum=sha256:278b23535e0c0047aba3e773dc6733320afcc029d045664ee56b6e0d272ec743 https://registry.npmjs.org/playwright-core/-/playwright-core-1.66.1.tgz /tmp/core.tgz
RUN mkdir -p /ui/node_modules/playwright-core && tar -xzf /tmp/core.tgz -C /ui/node_modules/playwright-core --strip-components=1
ENV NODE_PATH=/ui/node_modules
USER pwuser
