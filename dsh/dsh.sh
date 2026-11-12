#!/bin/sh
# SPDX-License-Identifier: LGPL-3.0-or-later
# dsh as installed by Dockerfile.agent. dsh-app-boot is patched there to load
# Node builtins with a plain require() instead of node-addon-require-builtin,
# an addon that decodes V8 machine code and works only on Node builds it
# recognises; --expose-internals is what makes the plain require() work.
# Same approach as numtide/llm-agents.nix packages/dsh/package.nix.
exec node --expose-internals /opt/dsh/node_modules/@deepseek-ai/dsh/lib/bin.js "$@"
