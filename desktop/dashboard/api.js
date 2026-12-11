// The only place the dashboard talks HTTP. A non-2xx or a broken JSON body is
// an error the caller can show, never a silently empty view.
export async function request(method, path, body) {
  const options = { method, headers: {} };
  if (body !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  const res = await fetch(path, options);
  if (!res.ok) throw new Error(`HTTP ${res.status}`);
  return res.json();
}

export const api = {
  status: () => request('GET', '/api/status'),
  fixRoutes: () => request('POST', '/api/routes/fix'),
  config: () => request('GET', '/api/config'),
  raw: () => request('GET', '/api/config/raw'),
  saveRaw: content => request('PUT', '/api/config/raw', { content }),
  route: (method, network, expose) => request(method, '/api/config/route', { network, expose }),
  iptables: (method, subnet_a, subnet_b) => request(method, '/api/config/iptables', { subnet_a, subnet_b }),
  expose: address => request('PUT', '/api/config/expose', { address }),
  token: (method, name, ip) => request(method, '/api/config/token', { name, ip }),
  hosts: value => request('PUT', '/api/config/hosts', { value }),
  proxy: (method, rule) => request(method, '/api/config/proxy', { rule }),
  basic: (loglevel, pong) => request('PUT', '/api/config/basic', { loglevel, pong }),
  discover: () => request('GET', '/api/config/discover'),
  containerDNS: (suffix, port) => request('PUT', '/api/config/container-dns', { suffix, port }),
  containers: () => request('GET', '/api/containers'),
  subnets: () => request('GET', '/api/subnets'),
  dnsStatus: () => request('GET', '/api/container-dns/status'),
  vmStatus: () => request('GET', '/api/vm/status'),
  vmHealth: () => request('GET', '/api/vm/health'),
  dataplane: () => request('GET', '/api/vm/dataplane/status'),
  reconcileStatus: () => request('GET', '/api/vm/reconcile/status'),
  gatewayReprobe: (from, to) => request('POST', '/api/vm/dataplane/gateway/reprobe', from ? { from, to } : undefined),
};
