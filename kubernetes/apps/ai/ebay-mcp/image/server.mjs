// Serves ebay-mcp, which only speaks stdio, as stateless Streamable HTTP on
// /mcp. This does what the package's own build/index.js does, with the HTTP
// handler of the MCP SDK it already uses. Those build/ paths are internal and
// can move between releases; smoke.sh catches that.
import { createServer } from 'node:http';
import { Readable } from 'node:stream';
import { pipeline } from 'node:stream/promises';
// ebay-mcp's own dependency, not listed in package.json so there is one copy.
import { createMcpHandler } from '@modelcontextprotocol/server';
import { EbayClient } from 'ebay-mcp/build/ebay/ebay-client.js';
import { readCredentials, readIsReadOnly, readToolFamilyNames } from 'ebay-mcp/build/environment.js';
import { createEbayMcpServer } from 'ebay-mcp/build/server.js';
import { pickToolFamilies } from 'ebay-mcp/build/tools/tool-families.js';

let client;
let toolSelection;
try {
  // One client for every request, because it caches eBay's access token.
  client = new EbayClient(readCredentials());
  toolSelection = { toolFamilies: pickToolFamilies(readToolFamilyNames()), isReadOnly: readIsReadOnly() };
} catch (error) {
  console.error(`ebay-mcp cannot start: ${error.message}`);
  process.exit(1);
}

const mcp = createMcpHandler(() => createEbayMcpServer(client, toolSelection), {
  onerror: (error) => console.error(`mcp: ${error.message}`),
});

async function answer(request, response) {
  const path = request.url.split('?', 1)[0];
  if (path === '/healthz') {
    response.end('ok\n');
    return;
  }
  if (path !== '/mcp') {
    response.writeHead(404).end();
    return;
  }
  const gone = new AbortController();
  response.on('close', () => gone.abort());
  const hasBody = request.method !== 'GET' && request.method !== 'HEAD';
  const reply = await mcp.fetch(
    new Request('http://localhost/mcp', {
      method: request.method,
      headers: request.headers,
      body: hasBody ? Readable.toWeb(request) : undefined,
      duplex: 'half',
      signal: gone.signal,
    }),
  );
  response.writeHead(reply.status, Object.fromEntries(reply.headers));
  if (reply.body) await pipeline(Readable.fromWeb(reply.body), response);
  else response.end();
}

const server = createServer((request, response) => {
  answer(request, response).catch((error) => {
    console.error(`http: ${error.message}`);
    if (response.headersSent) response.destroy();
    else response.writeHead(500).end();
  });
});
server.listen(8000, () => console.log('ebay-mcp is listening on port 8000'));
process.once('SIGTERM', () => server.close());
