// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || linux || windows) && !ios && cgo

#define MA_NO_DECODING
#define MA_NO_ENCODING
#define MA_NO_ENGINE
#define MA_NO_NODE_GRAPH
#define MA_NO_RESOURCE_MANAGER
#define MA_NO_GENERATION
#define MINIAUDIO_IMPLEMENTATION
#include "miniaudio.h"
