#!/usr/bin/env bash
# Builds the official RISC-V instruction tests for the machine of serv.
#
#   scripts/riscv-tests.sh path/to/riscv-tests path/to/out
#   SERV_TEST_RISCV=/full/path/to/out go test ./internal/rv -run TestOfficialInstructionTests
#
# The first is a checkout of github.com/riscv-software-src/riscv-tests; CI
# (.github/workflows/ci.yml, job riscv) pins the commit and the compiler. The
# sources and their macros are used as they are, with the flags of
# isa/Makefile; only the environment (env/p there) is ours, see
# internal/rv/testdata/riscv-tests. RISCV_PREFIX is what the name of the
# compiler begins with; when it is not set, riscv64-unknown-elf-.
#
# out/bare gets the tests for the bare machine, which is RV64IM, and out/linux
# those for Linux mode, which has compressed instructions, atomics and
# floating point too.
set -Eeuo pipefail

usage='usage: scripts/riscv-tests.sh path/to/riscv-tests path/to/out'
tests=${1:?$usage}
out=${2:?$usage}
ours=$(cd "$(dirname "$0")/.." && pwd)/internal/rv/testdata/riscv-tests
gcc=${RISCV_PREFIX:-riscv64-unknown-elf-}gcc

# build <folder> <number of the call that ends a program> <suite>...
build() {
  local folder=$1 call=$2 suite source
  shift 2
  mkdir -p "$out/$folder"
  for suite in "$@"; do
    for source in "$tests/isa/$suite"/*.S; do
      "$gcc" -march=rv64g -mabi=lp64d -static -mcmodel=medany -fvisibility=hidden -nostdlib -nostartfiles \
        "-DSERV_EXIT=$call" "-I$ours" "-I$tests/isa/macros/scalar" "-T$ours/link.ld" \
        "$source" -o "$out/$folder/$suite-$(basename "$source" .S)"
    done
  done
}

build bare 0 rv64ui rv64um
build linux 93 rv64ui rv64um rv64ua rv64uc rv64uf rv64ud
