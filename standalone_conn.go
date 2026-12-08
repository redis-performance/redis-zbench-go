package main

import "github.com/mediocregopher/radix/v3"

func getStandaloneConn(addr string, dial radix.ConnFunc, clients uint64) (*radix.Pool, error) {
	return radix.NewPool("tcp", addr, int(clients), radix.PoolConnFunc(dial), radix.PoolPipelineWindow(0, 0))
}
