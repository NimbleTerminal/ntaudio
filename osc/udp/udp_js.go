// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js

package udp

import "net"

type Server struct{}

func Listen(_ Config) (*Server, error) { return nil, ErrUnsupportedSurface }
func (*Server) Addr() net.Addr         { return nil }
func (*Server) Stats() Stats           { return Stats{} }
func (*Server) Close() error           { return nil }

type Client struct{}

func Dial(_ string) (*Client, error) { return nil, ErrUnsupportedSurface }
func (*Client) Close() error         { return nil }
