// Public, read-only release downloads. Every other bucket prefix stays private.
export default {
  async fetch(request, env) {
    if (request.method !== 'GET' && request.method !== 'HEAD') {
      return new Response('Method not allowed', { status: 405, headers: { Allow: 'GET, HEAD' } });
    }
    const url = new URL(request.url);
    const prefix = env.RELEASE_PREFIX;
    if (!prefix || !/^[a-zA-Z0-9][a-zA-Z0-9/_-]*\/$/.test(prefix)) {
      return new Response('Release origin unavailable', { status: 503 });
    }
    const key = url.pathname.slice(1);
    if (!/^[a-zA-Z0-9][a-zA-Z0-9/._-]*$/.test(key)
        || key.split('/').some(part => part === '..' || part === '.' || part === '')) {
      return new Response('Not found', { status: 404 });
    }
    if (!key.startsWith(prefix)) {
      return new Response('Not found', { status: 404 });
    }
    try {
      const object = request.method === 'HEAD'
        ? await env.RELEASES.head(key)
        : await env.RELEASES.get(key);
      if (!object) return new Response('Not found', { status: 404 });
      const headers = new Headers();
      object.writeHttpMetadata(headers);
      headers.set('etag', object.httpEtag);
      headers.set('content-length', String(object.size));
      headers.set('cache-control', 'public, max-age=31536000, immutable');
      headers.set('x-content-type-options', 'nosniff');
      return new Response(request.method === 'HEAD' ? null : object.body, { headers });
    } catch {
      return new Response('Release origin unavailable', { status: 503 });
    }
  }
};
