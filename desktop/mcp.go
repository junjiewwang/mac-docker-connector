package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpServerVersion = "0.1.0"
	// daemonCallTimeout bounds one call on the daemon's API.
	daemonCallTimeout = 8 * time.Second
	// daemonMaxBody bounds what one call reads back: reports are small.
	daemonMaxBody = 1 << 20
)

// The MCP server is a client of the running connector. `docker-connector mcp`
// speaks MCP over stdin/stdout and turns each tool into a call on the daemon's
// loopback dashboard API. It owns no state, so the page, the tools and any
// other client change the network through the same validated write path, and
// the tools never re-implement what the daemon already decides.
type daemon struct {
	base string
	http *http.Client
}

func newDaemon(host string, port int) *daemon {
	return &daemon{
		base: "http://" + net.JoinHostPort(host, fmt.Sprint(port)),
		http: &http.Client{Timeout: daemonCallTimeout},
	}
}

// call makes one request on the daemon's API. The dashboard handlers answer a
// refusal as 200 with ok=false, so that is turned back into an error here.
func (d *daemon) call(ctx context.Context, method, path string, body, out any) error {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("请求体编码失败: %w", err)
		}
		payload = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.base+path, payload)
	if err != nil {
		return fmt.Errorf("创建请求失败: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := d.http.Do(req)
	if err != nil {
		var refused *net.OpError
		if errors.As(err, &refused) || errors.Is(err, syscall.ECONNREFUSED) {
			return fmt.Errorf("连不上 docker-connector（%s）：请确认服务已启动，端口是否正确（-port）", d.base)
		}
		return fmt.Errorf("请求 %s 失败: %w", path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, daemonMaxBody))
	if err != nil {
		return fmt.Errorf("读取 %s 的响应失败: %w", path, err)
	}
	if res.StatusCode != http.StatusOK {
		// The VM proxy answers with its own explanation of what it could not reach.
		var failure struct {
			Message string `json:"message"`
			Hint    string `json:"hint"`
		}
		if json.Unmarshal(data, &failure) == nil && failure.Message != "" {
			if failure.Hint != "" {
				return fmt.Errorf("%s（%s）", failure.Message, failure.Hint)
			}
			return errors.New(failure.Message)
		}
		return fmt.Errorf("守护进程对 %s 返回 %d：%s", path, res.StatusCode, firstLine(data))
	}
	var verdict struct {
		OK      *bool  `json:"ok"`
		Message string `json:"message"`
	}
	// A GET carries ok as a report of its own (a listing that is not fresh
	// answers ok=false with its data); only a write is refused by it.
	if err := json.Unmarshal(data, &verdict); err == nil && method != http.MethodGet &&
		verdict.OK != nil && !*verdict.OK {
		if verdict.Message == "" {
			return fmt.Errorf("守护进程拒绝了 %s", path)
		}
		return errors.New(verdict.Message)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("解析 %s 的响应失败: %w", path, err)
	}
	return nil
}

func (d *daemon) get(ctx context.Context, path string, out any) error {
	return d.call(ctx, http.MethodGet, path, nil, out)
}

func firstLine(data []byte) string {
	for i, b := range data {
		if b == '\n' {
			return string(data[:min(i+1, 200)])
		}
	}
	if len(data) > 200 {
		return string(data[:200])
	}
	return string(data)
}

// runMCP serves the tools over stdio until the client disconnects. stdout
// carries JSON-RPC only, so every diagnostic of this process goes to stderr.
func runMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	apiHost := fs.String("host", "127.0.0.1", "address the connector's dashboard API listens on")
	apiPort := fs.Int("port", port, "port the connector's dashboard API listens on")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	server := mcp.NewServer(
		&mcp.Implementation{Name: "docker-connector", Version: mcpServerVersion},
		&mcp.ServerOptions{Instructions: mcpInstructions},
	)
	addTools(server, newDaemon(*apiHost, *apiPort))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

const mcpInstructions = "本机 docker-connector 的工具：放行容器网段、查容器地址与可解析域名、" +
	"让两个子网的容器互通。写入类工具在返回前会等配置热加载（约 2 到 15 秒）并报告是否真的生效，" +
	"effective=false 时按 detail 的提示继续，不要重复写入。" +
	"子网对的状态 untested（未检验）表示还没有真实流量经过，不等于不通。"
