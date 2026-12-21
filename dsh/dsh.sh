#!/bin/sh
# SPDX-License-Identifier: LicenseRef-MITNC-1.0
# dsh loads Node builtins through an addon that decodes V8 machine code and
# fails on Node builds it does not know. The Dockerfile patches that to a
# plain require(), which --expose-internals allows (as llm-agents.nix does).
exec node --expose-internals \
  /opt/dsh/node_modules/@deepseek-ai/dsh/lib/bin.js "$@"
