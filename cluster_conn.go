package main

import "github.com/mediocregopher/radix/v3"

func getOSSClusterConn(addr string, dial radix.ConnFunc, clients uint64) (*radix.Cluster, error) {
	poolFunc := func(network, addr string) (radix.Client, error) {
		return radix.NewPool(network, addr, int(clients), radix.PoolConnFunc(dial), radix.PoolPipelineWindow(0, 0))
	}
	return radix.NewCluster([]string{addr}, radix.ClusterPoolFunc(poolFunc))
}
