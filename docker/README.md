# desktop-connector

  Connect to `docker-connector` in `macOS`/`Windows` host and route the request from `macOS`/`Windows` host to the container correctly.

## Usage

```bash
$ docker run -it -d --net host --cap-add NET_ADMIN --restart always --name desktop-connector wenjunxiao/desktop-docker-connector
```

### Data plane

By default the connector creates a `tun` device and the kernel forwards the
packets, which needs `NET_ADMIN` and `/dev/net/tun`, and is subject to the
engine's forwarding firewall. With `-dataplane netstack` a user-space network
stack ends the TCP, UDP and ICMP sessions itself and connects to each
container from the connector process: no capability beyond the default ones
and no `tun` device are needed.

```bash
# service mode: the host decides which networks may be reached (the same API the host already polls)
$ docker run -it -d --net host --restart always --name desktop-connector \
    wenjunxiao/desktop-docker-connector desktop-connector -mode service -dataplane netstack

# container mode: the reachable networks are given on the command line
$ docker run -it -d --net host --restart always --name desktop-connector \
    wenjunxiao/desktop-docker-connector desktop-connector -dataplane netstack \
    -allow 172.17.0.0/16,172.18.0.0/16,172.19.0.0/16
```

- Every destination is denied until it is allowed: in service mode by the
  host's desired state, in container mode by `-allow`. A denied destination
  gets no answer at all.
- With `netstack` the HTTP API (`-http-port`, default 2522) is served on
  `127.0.0.1` inside the container and on the tunnel address, for the host.
- `GET /api/dataplane/status` reports the data plane, the allowed networks and
  its counters.
- **Containers of different networks reach each other** where the engine's own
  isolation keeps them apart (it drops their traffic, as Kiri does): the
  `netstack` data plane in service mode answers, as the gateway of each
  network's bridge, what containers send to another network that is paired with
  theirs. A pair is the host config's `iptables A+B`. The connector takes a
  pair over only where it has seen the kernel drop the traffic: the first
  connection of a pair is held back for 60 ms for the kernel's own handling to
  show, and tested again after `-gateway-reprobe` (default `60s`). It needs
  `--network host` and the default `NET_RAW`, needs no `NET_ADMIN` and writes
  no rule.
  - The destination sees a gateway address as the source, the one of the
    network the request came from.
  - IP fragments are not forwarded: datagrams large enough to be fragmented
    do not arrive. UDP and ICMP have no handshake to test with, and go
    through until a connection's SYN has shown otherwise.
  - `GET /api/dataplane/status` reports a `gateway` section: each pair with
    what the kernel was seen to do with it (`untested`, `dropped`, `forwarded`,
    `rejected`) and the evidence, and each bridge served.
  - `POST /api/dataplane/gateway/reprobe` with
    `{"from":"172.17.0.0/16","to":"172.19.0.0/16"}` (or nothing, for every
    pair) tests the kernel again on each pair's next connection.
- Pings are relayed through the connector's ICMP socket: the raw one, or the
  unprivileged ping one where the process has no `NET_RAW`. Where neither can
  be opened, pings go unanswered and TCP and UDP are not affected.
- The image's entry point is the binary: to pass flags, name it first.
- `-addr` must be the host's tunnel network, or packets to the connector's
  own address are dropped as destinations it does not have. `-addr` defaults
  to `192.168.251.1/24`, which must match the host; otherwise pass the host's.
- **Container names on the host**: mount the daemon's socket and say where it
  is, and the connector lists the running containers for the host, which
  resolves `<container>.<suffix>` and `<service>.<project>.<suffix>` (Compose)
  to their addresses:

  ```bash
  -v /var/run/docker.sock:/var/run/docker.sock:ro -docker-socket /var/run/docker.sock
  ```

  The listing is read from the socket, read-only; the socket is not mounted
  and names are not resolved. On the host side, set the suffix in its config
  with `container-dns <suffix>` (see its README). `GET /api/docker/containers`
  shows the listing as the host reads it.
## Compile

### Docker

```bash
$ docker build -t desktop-docker-connector .
```

### Local
  Local compile
```bash
$ GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -tags netgo -o desktop-connector .
```

## Dev

### Centos
  Build dev docker image
```bash
$ docker run -it --name centos-go centos:7 bash
> yum install -y epel-release
> yum install go net-tools tcpdump initscripts
> go env -w GOPROXY=https://goproxy.cn,direct
$ docker commit centos-go centos-go
```

  Run with the dev image
```bash
$ docker run -it --cap-add NET_ADMIN -v $PWD:/workspace --workdir /workspace centos-go bash
> # go mod init main
> go env -w GOPROXY=https://goproxy.cn,direct
> go run .
```
  Or build
```bash
$ go build -ldflags "-s -w" -tags netgo -o desktop-connector .
```

### Alpine

```bash
$ docker run -it --cap-add NET_ADMIN --net host -v $PWD:/workspace --workdir /workspace golang:1.13.5-alpine3.10 bash
> go env -w GOPROXY=https://goproxy.cn,direct
> go run .
```
  To install other tools, such as `iptables`, replace apk repository source to avalibale one, such as in china
```bash
sed -i 's/dl-cdn.alpinelinux.org/mirrors.ustc.edu.cn/g' /etc/apk/repositories
```

## Multi-Platform

  Build a multi-platform using [buildx](https://docs.docker.com/buildx/working-with-buildx/).
  First, must create target platforms build env and use it.
```bash
$ docker buildx create --platform linux/amd64,linux/arm64/v8 --use
```

### Push

  Build and push to hub directly.
```bash
$ docker buildx build --platform linux/amd64,linux/arm64/v8 -t wenjunxiao/desktop-docker-connector:latest . --push
```
  
### Local
  In the local development environment, you can use `--load` to save to local mirror,
  but only a single platform can be used at a time.

  Build an example for platform `linux/arm64`, that only prints platform.
```bash
$ cat <<EOF | docker buildx build --platform linux/arm64/v8 -t demo:arm64 - --load
FROM --platform=\$BUILDPLATFORM golang:1.13.5-alpine3.10 AS builder
ARG TARGETPLATFORM
ARG BUILDPLATFORM
WORKDIR /build
RUN echo $'package main\n\
import (\n\
	"fmt"\n\
	"runtime"\n\
)\n\n\
func main() {\n\
  fmt.Printf("runtime GOARCH: %s\\\n", runtime.GOARCH)\n' > main.go \
  && echo "  fmt.Println(\"build on \$BUILDPLATFORM, build for \$TARGETPLATFORM\")" >> main.go \
  && echo "}" >> main.go
RUN cat main.go && CGO_ENABLED=0 GOARCH=\${TARGETPLATFORM:6} GOOS=linux go build -a -o demo .

FROM alpine:3.10
COPY --from=builder /build/ /usr/bin/
EOF
```
  Run with image `demo:arm64`
```bash
$ docker run --rm -it demo:arm64 sh
WARNING: The requested image's platform (linux/arm64) does not match the detected host platform (linux/amd64) and no specific platform was requested
/ # demo
runtime GOARCH: arm64
build on linux/amd64, build for linux/arm64
```
  Run with image `demo:arm64` and platform `linux/arm64`
```bash
$ docker run --rm -it --platform linux/arm64 demo:arm64 sh
/ # demo
runtime GOARCH: arm64
build on linux/amd64, build for linux/arm64
```

## Advance

  Advanced feature depends on `iptables` tool. But all rules of `iptables` will be cleared after restart, so the connector will set all the rules from [desktop](../desktop) after restart.
  
### Connect Two Subnet
  Two sub bridge net created by follow command
```bash
$ docker network create --subnet 172.18.0.0/16 net1
$ docker network create --subnet 172.19.0.0/16 net2
```
  Start two containers using the above IPs respectively, and then ping each other after both started.
```bash
$ docker run --rm -it -e "PS1=`ifconfig eth0 | sed -nr 's/.*inet (addr:)?(([0-9]*\.){3}[0-9]*).*/\2/p'`> " --net static alpine sh
172.18.0.3> ping -c 1 -W 1 172.19.0.2
PING 172.19.0.2 (172.19.0.2): 56 data bytes

--- 172.19.0.2 ping statistics ---
1 packets transmitted, 0 packets received, 100% packet loss
```

```bash
$ docker run --rm -it -e "PS1=`ifconfig eth0 | sed -nr 's/.*inet (addr:)?(([0-9]*\.){3}[0-9]*).*/\2/p'`> " --net test alpine sh
172.19.0.2> ping -c 1 -W 1 172.18.0.3
PING 172.18.0.3 (172.18.0.3): 56 data bytes

--- 172.18.0.3 ping statistics ---
1 packets transmitted, 0 packets received, 100% packet loss
```
  
  If you want the two containers to be able to access each other, you need to enter the connector container and execute the following command
```bash
$ docker exec -it desktop-connector sh
$ docker exec -it desktop-connector sh
> route -n
Kernel IP routing table
Destination     Gateway         Genmask         Flags Metric Ref    Use Iface
0.0.0.0         192.168.65.1    0.0.0.0         UG    0      0        0 eth0
127.0.0.0       0.0.0.0         255.0.0.0       U     0      0        0 lo
172.17.0.0      0.0.0.0         255.255.0.0     U     0      0        0 docker0
172.18.0.0      0.0.0.0         255.255.0.0     U     0      0        0 br-bde9105adf96
172.19.0.0      0.0.0.0         255.255.0.0     U     0      0        0 br-b0bc2fea23d4
192.168.65.0    0.0.0.0         255.255.255.0   U     0      0        0 eth0
192.168.65.5    0.0.0.0         255.255.255.255 UH    0      0        0 services1
```
  The iface of subnet `172.18.0.0/16` is `br-bde9105adf96`, and the iface of subnet `172.19.0.0/16` is `br-b0bc2fea23d4`.
  Connect them by following commands in connector container
```bash
$ iptables -I DOCKER-USER -i br-bde9105adf96 -o br-b0bc2fea23d4 -j ACCEPT
$ iptables -I DOCKER-USER -i br-b0bc2fea23d4 -o br-bde9105adf96 -j ACCEPT
```
  Then, ping the two subnet again.
```bash
172.18.0.3> ping -c 1 -W 1 172.19.0.2
PING 172.19.0.2 (172.19.0.2): 56 data bytes
64 bytes from 172.19.0.2: seq=0 ttl=63 time=0.227 ms

--- 172.19.0.2 ping statistics ---
1 packets transmitted, 1 packets received, 0% packet loss
round-trip min/avg/max = 0.227/0.227/0.227 ms
```
```bash
172.19.0.2> ping -c 1 -W 1 172.18.0.3
PING 172.18.0.3 (172.18.0.3): 56 data bytes
64 bytes from 172.18.0.3: seq=0 ttl=63 time=0.187 ms

--- 172.18.0.3 ping statistics ---
1 packets transmitted, 1 packets received, 0% packet loss
round-trip min/avg/max = 0.187/0.187/0.187 ms
```

### DNS Resolve

  The connector container provider a simple dns server, which only resolve some special domain.
  Route the dns request to connector
```bash
$ iptables -t nat -I PREROUTING -p udp --dport 53 -m string --algo bm --string local -j DNAT --to-destination 192.168.251.1
```
  Show the rules
```bash
$ iptables -t nat -L PREROUTING -vn --line-number
```
  Delete the rule
```bash
$ iptables -t nat -D PREROUTING <num>
```

### Multi-Subnet

If a container has more than one subnet, which is added by `docker network connect`, you need to specify `rt_table` for each subnet (Please install `iproute2` in you container).
```bash
$ ip rule add from <interface_IP> table <rt_table> prio 1
$ ip route add default via <gateway_IP> dev <interface> table <rt_table>
```
For example, add two `rt_table`
```bash
$ echo "201   rt1" >> /etc/iproute2/rt_tables
$ echo "202   rt2" >> /etc/iproute2/rt_tables
```
and then specify `rt_table` for two subnet `172.100.0.1/16` and `172.17.0.1/16`
```bash
# specify for 172.100.0.1/16
$ ip route add default via 172.100.0.1 dev `ip addr show | grep 172.100.0 | awk '{print $NF}'` table rt1
$ ip rule add from `ip addr show | grep 172.100.0 | awk '{print $2}' | awk -F/ '{print $1}'` table rt1 prio 1
# specify for 172.17.0.0/16
$ ip route add default via 172.17.0.1 dev `ip addr show | grep 172.17.0 | awk '{print $NF}'` table rt2
$ ip rule add from `ip addr show | grep 172.17.0 | awk '{print $2}' | awk -F/ '{print $1}'` table rt2 prio 1
```

