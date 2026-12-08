package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"time"

	"filipecosta90/redis-zbench-go/internal/tlsbench"
	"github.com/mediocregopher/radix/v3"
)

type tlsOptions struct {
	enabled       bool
	ca, cert, key string
	measurement   tlsbench.Options
}

func (o tlsOptions) configure() (*tls.Config, *tlsbench.Recorder, error) {
	if !o.enabled {
		if o.ca != "" || o.cert != "" || o.key != "" || o.measurement.Groups != "" || o.measurement.Version != "" || o.measurement.ExpectedSuite != "" || o.measurement.Percentiles != "" {
			return nil, nil, fmt.Errorf("TLS options require --tls")
		}
		return nil, nil, nil
	}
	cfg, err := tlsbench.LoadClientConfig(o.ca, o.cert, o.key)
	if err != nil {
		return nil, nil, err
	}
	recorder, err := o.measurement.Configure(cfg)
	return cfg, recorder, err
}

// Radix v3 has no custom net.Dialer hook. Its TLS path must be replaced before
// NewConn, while retaining its ten-second connect/read/write timeout defaults.
func newConnFunc(ctx context.Context, password string, cfg *tls.Config, recorder *tlsbench.Recorder, dialer *net.Dialer) radix.ConnFunc {
	return func(network, address string) (radix.Conn, error) {
		if cfg == nil {
			return radix.Dial(network, address, radix.DialAuthPass(password))
		}
		raw, err := recorder.Dial(ctx, network, address, dialer, cfg)
		if err != nil {
			return nil, err
		}
		conn := radix.NewConn(&deadlineConn{Conn: raw, timeout: 10 * time.Second})
		if password != "" {
			if err := conn.Do(radix.Cmd(nil, "AUTH", password)); err != nil {
				conn.Close()
				return nil, fmt.Errorf("Redis AUTH: %w", err)
			}
		}
		return conn, nil
	}
}

type deadlineConn struct {
	net.Conn
	timeout time.Duration
}

func (c *deadlineConn) Read(p []byte) (int, error) {
	if err := c.Conn.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *deadlineConn) Write(p []byte) (int, error) {
	if err := c.Conn.SetWriteDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}
