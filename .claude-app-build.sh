#!/bin/bash
# Build the patched jetkvm_app inside the devcontainer, using the buildkit
# we built from rv1106-system. Mirrors the gcc retry wrapper from the
# buildkit build since the Rosetta translation bugs hit the cross gcc the
# same way regardless of which project is compiling.
set -euxo pipefail

cd /build

# Host deps (Go + basic build tools). Note: the project's Makefile uses
# whatever 'go' is on PATH; we want 1.25+. The devcontainer image has
# golang-go in apt but it might be older — install from the official tar.
export DEBIAN_FRONTEND=noninteractive
apt-get update >/dev/null
apt-get install -y --no-install-recommends \
  build-essential make cmake ca-certificates curl xz-utils zstd \
  patch pkg-config git \
  python3 python3-pip python3-setuptools python3-venv \
  gnupg file >/dev/null
# LVGL's KConfig integration needs kconfiglib at configure time.
# LVGL's lv_conf preprocessing creates its own venv and installs pcpp,
# so python3-venv is required for that.
pip3 install --quiet kconfiglib pcpp

# Node 22 (per ui/package.json engines.node ^22.21.1) for the frontend build.
# NodeSource ships current; default apt nodejs on jammy is far too old.
if ! command -v node >/dev/null || ! node --version | grep -q "^v22\."; then
  curl -fsSL https://deb.nodesource.com/setup_22.x | bash -
  apt-get install -y --no-install-recommends nodejs >/dev/null
fi
node --version
npm --version

# Install Go 1.25.1 (matching the project's Dockerfile.build).
if ! /usr/local/go/bin/go version 2>/dev/null | grep -q "go1.25"; then
  curl -fsSL https://go.dev/dl/go1.25.1.linux-amd64.tar.gz -o /tmp/go.tar.gz
  rm -rf /usr/local/go
  tar -C /usr/local -xzf /tmp/go.tar.gz
  rm /tmp/go.tar.gz
fi
export PATH=/usr/local/go/bin:$PATH
go version

# Extract buildkit if it isn't there. The repo-relative path is
# /buildkit/buildkit.tar.zst (mounted as -v ../rv1106-system:/buildkit).
RK_ARCH=arm-rockchip830-linux-uclibcgnueabihf
BK=/opt/jetkvm-native-buildkit
if [ ! -d "$BK/$RK_ARCH" ]; then
  mkdir -p "$BK"
  echo "extracting buildkit..."
  # zstd tarball was made with --long=31; need same on decompress.
  tar --use-compress-program="zstd -d --long=31" -xf /buildkit/buildkit.tar.zst -C "$BK"
  ls "$BK" | head
fi

# Install retry wrappers IN-PLACE in the toolchain bin dir. CMake records
# absolute paths to the compiler at configure time, so PATH-based shadowing
# doesn't intercept. Rename real binaries to .orig and put wrappers at
# the original names; wrappers exec .orig.
# Rosetta x86_64 translation hits non-deterministic segfaults — gcc/g++
# drivers report exit 4 when cc1/cc1plus/as crash. Retry up to 8 times.
for tool in gcc g++; do
  REAL_BIN="${BK}/bin/${RK_ARCH}-${tool}"
  if [ ! -f "${REAL_BIN}.orig" ]; then
    mv "${REAL_BIN}" "${REAL_BIN}.orig"
    cat > "${REAL_BIN}" <<EOF
#!/bin/bash
set -u
for attempt in 1 2 3 4 5 6 7 8; do
  "${REAL_BIN}.orig" "\$@"
  rc=\$?
  case \$rc in
    4|137|139) ;;
    *) exit \$rc ;;
  esac
  echo "claude-retry: ${tool} rc=\$rc on attempt \$attempt; retrying..." >&2
  sleep 1
done
echo "claude-retry: ${tool} kept crashing 8x; giving up" >&2
exit \$rc
EOF
    chmod +x "${REAL_BIN}"
  fi
done
export PATH="${BK}/bin:$PATH"
which ${RK_ARCH}-gcc ${RK_ARCH}-g++
${RK_ARCH}-gcc --version | head -1

# Wrap Go's internal toolchain too — its asm/compile/link binaries are
# also x86_64 Linux and hit the same Rosetta translation bug. Same
# rename-and-wrap-with-retry pattern.
GO_TOOL_DIR=/usr/local/go/pkg/tool/linux_amd64
for gotool in asm compile link cgo vet pack; do
  TBIN="${GO_TOOL_DIR}/${gotool}"
  if [ -f "$TBIN" ] && [ ! -f "${TBIN}.orig" ]; then
    mv "$TBIN" "${TBIN}.orig"
    cat > "$TBIN" <<EOF
#!/bin/bash
# Go inspects its tools via 'compile -V=full' etc. and parses the
# binary's name from output, so we MUST preserve argv[0] as "${gotool}",
# not "${gotool}.orig". exec -a does that. Subshell so the parent can
# capture rc and retry.
set -u
for attempt in 1 2 3 4 5 6 7 8; do
  ( exec -a "${gotool}" "${TBIN}.orig" "\$@" )
  rc=\$?
  case \$rc in
    137|139) ;;
    *) exit \$rc ;;
  esac
  echo "claude-retry: go-${gotool} rc=\$rc on attempt \$attempt; retrying..." >&2
  sleep 1
done
echo "claude-retry: go-${gotool} kept crashing 8x; giving up" >&2
exit \$rc
EOF
    chmod +x "$TBIN"
  fi
done
ls "$GO_TOOL_DIR"/*.orig 2>/dev/null | head

# Unit tests for pure-logic packages. Run AFTER the ARM build so a
# Rosetta hiccup in the test harness doesn't gate a known-good binary.
# -vet=off because vet runs under Rosetta and has its own segfault
# surface; correctness is what we care about, not lint.
#
# NOTE: moved further down — see after build step.

# Build the frontend first so the //go:embed all:static directive finds
# real artifacts (not the placeholder index.html). Vite output lands in
# static/ via --emptyOutDir.
echo "=== building UI ==="
( cd /build/ui && npm ci --no-audit --no-fund && npm run build:device )

# Now the Go + cgo build. The frontend output is already in static/.
echo "=== building jetkvm_app ==="
make _build_dev_inner SKIP_UI_BUILD=1 VERSION_DEV=0.0.1-snapshot-patch

file bin/jetkvm_app
ls -la bin/jetkvm_app
echo "BUILD OK: bin/jetkvm_app ready"

# Run unit tests after the build. Test failures are surfaced but don't
# fail the overall script — the binary is already produced. -vet=off
# avoids running vet on every package under Rosetta.
echo "=== running api unit tests (post-build) ==="
if ( cd /build && go test -vet=off ./internal/api/... ); then
  echo "TESTS OK"
else
  echo "TESTS FAILED (binary still built, deploy at your discretion)" >&2
fi
