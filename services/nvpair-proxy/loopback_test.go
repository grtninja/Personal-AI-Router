// SPDX-FileCopyrightText: Copyright (c) 2026 Forgekeeper Studios.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nvpair-shared/engines"
)

func TestFacadeListenAddress_ScopeSelectsBindAddress(t *testing.T) {
	ordinary := &facade{port: 1234}
	assert.Equal(t, ":1234", ordinary.listenAddress(ordinary.port), "ordinary facades keep wildcard bind")

	memryx := &facade{port: 0, loopbackOnly: true}
	assert.Equal(t, "127.0.0.1:0", memryx.listenAddress(memryx.port), "opt-in facade binds IPv4 loopback")
	ln, err := memryx.listen()
	require.NoError(t, err, "bind loopback listener")
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	require.True(t, ok, "listener address type")
	assert.True(t, addr.IP.Equal(net.ParseIP("127.0.0.1")), "listener must not bind a wildcard or remote interface")
}

func TestMemryXLoopbackEnable_RebindKeepsImmutableScope(t *testing.T) {
	redirectConfigDir(t)
	p := NewProxy(NewCodec(&bytes.Buffer{}))
	p.serveCtx = t.Context()
	t.Cleanup(func() { p.shutdown(context.Background()) })

	firstPort := freeTCPPort(t)
	enabled, err := p.enableFacade(enableFacadeParams{
		Engine: engines.NameMemryX, Port: firstPort, IgnorePersistedPort: true, LoopbackOnly: true,
	})
	require.NoError(t, err, "enable MemryX loopback facade")
	require.Equal(t, enableFacadeResult{Engine: engines.NameMemryX, Port: firstPort, LoopbackOnly: true}, enabled)
	enabledJSON, err := json.Marshal(enabled)
	require.NoError(t, err)
	assert.Contains(t, string(enabledJSON), `"loopbackOnly":true`, "active scope is explicitly reported")
	f := p.facadeFor(engines.NameMemryX)
	require.NotNil(t, f)
	require.True(t, f.loopbackOnly)

	connectLoopback := func(port int) {
		t.Helper()
		_, _, split, _, _ := f.servingState()
		require.NotNil(t, split)
		addr, ok := split.Addr().(*net.TCPAddr)
		require.True(t, ok)
		require.True(t, addr.IP.Equal(net.ParseIP("127.0.0.1")), "actual serving listener must remain loopback-only")
		require.Equal(t, port, addr.Port)
		conn, dialErr := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
		require.NoError(t, dialErr, "connect to loopback port %d", port)
		require.NoError(t, conn.Close())
	}
	connectLoopback(firstPort)

	same, err := p.enableFacade(enableFacadeParams{Engine: engines.NameMemryX, LoopbackOnly: true})
	require.NoError(t, err, "same-scope re-enable remains idempotent")
	assert.Equal(t, enabled, same)
	_, err = p.enableFacade(enableFacadeParams{Engine: engines.NameMemryX})
	require.Error(t, err, "opposite-scope re-enable must be rejected")
	assert.True(t, f.loopbackOnly, "contradictory enable cannot change scope")

	secondPort := freeTCPPort(t)
	require.NoError(t, f.setPort(secondPort), "loopback-only port rebind")
	connectLoopback(secondPort)
	assert.True(t, f.loopbackOnly, "successful rebind keeps original scope")

	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "reserve loopback rebind failure port")
	defer occupied.Close()
	failedPort := occupied.Addr().(*net.TCPAddr).Port
	require.Error(t, f.setPort(failedPort), "occupied port rebind must fail")
	assert.True(t, f.loopbackOnly, "failed rebind cannot change scope")
	assert.Equal(t, secondPort, f.port, "failed rebind leaves the active port unchanged")
	connectLoopback(secondPort)
}

func TestFacadeEnable_LoopbackOptInIsMemryXOnlyAndOmittedByDefault(t *testing.T) {
	p := NewProxy(NewCodec(&bytes.Buffer{}))
	_, err := p.enableFacade(enableFacadeParams{Engine: "ollama", Port: 1234, LoopbackOnly: true})
	require.Error(t, err, "ordinary engine cannot request loopbackOnly")

	memryx, ok := profileFor(engines.NameMemryX)
	require.True(t, ok)
	// Model an already-published wildcard facade without actually opening a wildcard socket.
	p.facades = map[string]*facade{engines.NameMemryX: newFacade(p, memryx, NewDiscovery(), 1234)}
	_, err = p.enableFacade(enableFacadeParams{Engine: engines.NameMemryX, LoopbackOnly: true})
	require.ErrorContains(t, err, "already enabled with loopbackOnly=false")
	require.False(t, p.facades[engines.NameMemryX].loopbackOnly)
	unchanged, err := p.enableFacade(enableFacadeParams{Engine: engines.NameMemryX})
	require.NoError(t, err, "same default scope remains idempotent")
	assert.Equal(t, enableFacadeResult{Engine: engines.NameMemryX, Port: 1234}, unchanged)
	encoded, err := json.Marshal(enableFacadeResult{Engine: "ollama", Port: 1234})
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "loopbackOnly", "ordinary enable result preserves its existing JSON shape")
}

func TestMemryXLoopbackCapability_NoBindAndScoped(t *testing.T) {
	var output bytes.Buffer
	p := NewProxy(NewCodec(&output))
	id := json.RawMessage(`1`)
	p.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: "facade/capabilities", Params: json.RawMessage(`{"engine":"memryx"}`)})
	var reply struct {
		Result map[string]any `json:"result"`
	}
	require.NoError(t, json.Unmarshal(output.Bytes(), &reply))
	require.Equal(t, map[string]any{"engine": engines.NameMemryX, "loopbackOnly": true}, reply.Result)
	require.Empty(t, p.enabledFacades(), "capability query never binds or creates a facade")
	output.Reset()
	p.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: "facade/capabilities", Params: json.RawMessage(`{"engine":"ollama"}`)})
	var invalid struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(output.Bytes(), &invalid))
	require.Equal(t, -32602, invalid.Error.Code)
	require.Empty(t, p.enabledFacades())
}
