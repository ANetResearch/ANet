#!/bin/sh
# One pass of the namespace-lab campaign: NAT traversal through a relay
# for every stack that has one, then latency and throughput on a 20 ms
# Internet, then the same under loss. Results go to results/lab-*.json.
set -u
cd "$(dirname "$0")"
NB=./bin/netbench
OPTS='{"stun":"11.0.0.10:3478"}'
ALL=tcp,libp2p,iroh,easytier,ironwood,pinecone
RELAYED=libp2p,iroh,easytier,ironwood,pinecone
mkdir -p results
for t in cone-cone cone-sym sym-sym pub-sym; do
  $NB lab up $t || exit 1
  $NB run -lab $t -stacks $RELAYED -scenarios relay -relay-runs 5 -wait 20s -relayed 10MiB -opts "$OPTS" -out results/lab-$t.json
done
$NB lab up flat || exit 1
$NB run -lab flat -stacks $ALL -scenarios connect,rtt,throughput,relay -warm 30 -cold 5 -rtt 100 -sizes 1MiB,100MiB -relay-runs 3 -wait 20s -opts "$OPTS" -out results/lab-flat.json
for t in loss1 loss5 loss20; do
  $NB lab up $t || exit 1
  $NB run -lab $t -stacks $ALL -scenarios rtt,throughput -rtt 100 -sizes 10MiB -opts "$OPTS" -out results/lab-$t.json
done
$NB lab down
echo "campaign finished"
