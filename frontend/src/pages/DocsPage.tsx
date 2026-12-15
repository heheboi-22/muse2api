import { useOutletContext } from 'react-router-dom';
import { useAuth } from '../lib/auth';
import type { ShellOutletContext } from '../components/AppShell';
import { CodeBlock } from '../components/CodeBlock';

export function DocsPage() {
  const { status } = useOutletContext<ShellOutletContext>();
  const { apiKey } = useAuth();

  const baseUrl = (
    status?.config?.public_base ||
    status?.public_base ||
    status?.base_url?.replace(/\/v1\/?$/, '') ||
    window.location.origin
  ).replace(/\/+$/, '');
  const key = apiKey || 'YOUR_API_KEY';

  const curlChat = `curl -N "${baseUrl}/v1/chat/completions" \\
  -H "Authorization: Bearer ${key}" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "muse-spark",
    "stream": true,
    "messages": [
      { "role": "user", "content": "Summarize today'\''s agenda in 3 bullets." }
    ]
  }'`;

  const pythonSdk = `from openai import OpenAI

client = OpenAI(
    base_url="${baseUrl}/v1",
    api_key="${key}",
)

resp = client.chat.completions.create(
    model="muse-spark",
    messages=[{"role": "user", "content": "Hello from Python!"}],
)
print(resp.choices[0].message.content)`;

  const imageCurl = `curl -X POST "${baseUrl}/v1/images/generations" \\
  -H "Authorization: Bearer ${key}" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "muse-image",
    "prompt": "A shiba inu wearing an astronaut helmet, neon cyberpunk style",
    "size": "1:1",
    "response_format": "url"
  }'`;

  const videoCurl = `# 1. Submit async video task
curl -X POST "${baseUrl}/v1/videos" \\
  -H "Authorization: Bearer ${key}" \\
  -H "Content-Type: application/json" \\
  -d '{"model":"muse-video","prompt":"A cat walking on sunny grass","duration":5,"size":"16:9"}'

# 2. Poll task status until status == "succeeded"
curl "${baseUrl}/v1/videos/<task_id>" \\
  -H "Authorization: Bearer ${key}"`;

  const anthropicCurl = `curl "${baseUrl}/v1/messages" \\
  -H "x-api-key: ${key}" \\
  -H "anthropic-version: 2023-06-01" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "muse-spark",
    "max_tokens": 1024,
    "messages": [
      { "role": "user", "content": "Hello via Anthropic Messages API." }
    ]
  }'`;

  const webhookPayload = `{
  "event": "message.created",
  "account_id": "3507cc8fa0ef",
  "account_label": "primary-muse",
  "thread_id": "9d33a76b-39d4-4a7b-8fd0-e8d7b24f3c47",
  "thread_title": "Project Chat",
  "message_id": "msg_01...",
  "role": "assistant",
  "content": "Assistant reply content...",
  "timestamp": 1765780000
}`;

  const webhookVerify = `import crypto from 'node:crypto';

// Headers sent by Muse2API:
//   X-Muse2API-Event: message.created | approval.requested | webhook.test
//   X-Webhook-Secret: <configured shared secret>
export function verifyWebhookSecret(headerSecret, expectedSecret) {
  if (!expectedSecret) return true;
  const a = Buffer.from(headerSecret || '');
  const b = Buffer.from(expectedSecret);
  return a.length === b.length && crypto.timingSafeEqual(a, b);
}`;

  return (
    <div className="m2a-stack" style={{ gap: 20 }}>
      <div className="m2a-page-header">
        <div>
          <h1 className="m2a-page-title">API Documentation</h1>
          <p className="m2a-page-subtitle">
            Drop-in OpenAI and Anthropic compatible endpoints plus per-account outbound webhook delivery.
          </p>
        </div>
      </div>

      <div className="m2a-panel">
        <div className="m2a-panel-header">
          <h2 className="m2a-panel-title">Available Models</h2>
          <span className="m2a-mono m2a-muted">{baseUrl}/v1</span>
        </div>
        <div className="m2a-table-wrap">
          <table className="m2a-table">
            <thead>
              <tr>
                <th>Model ID</th>
                <th>Capability</th>
                <th>Primary Endpoint</th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <td className="m2a-mono">muse-spark</td>
                <td>Text / code chat with SSE streaming and optional thread_id</td>
                <td className="m2a-mono">POST /v1/chat/completions, POST /v1/responses, POST /v1/messages</td>
              </tr>
              <tr>
                <td className="m2a-mono">muse-image</td>
                <td>Text-to-image generation &amp; reference image editing</td>
                <td className="m2a-mono">POST /v1/images/generations, POST /v1/images/tasks</td>
              </tr>
              <tr>
                <td className="m2a-mono">muse-video</td>
                <td>Async text-to-video &amp; image-to-video generation</td>
                <td className="m2a-mono">POST /v1/videos → GET /v1/videos/&#123;id&#125;</td>
              </tr>
            </tbody>
          </table>
        </div>
        <div className="m2a-panel-body" style={{ paddingTop: 10 }}>
          <p className="m2a-muted" style={{ margin: 0, fontSize: 12.5, lineHeight: 1.6 }}>
            Common aliases (<code className="m2a-mono">gpt-4o</code>, <code className="m2a-mono">claude-sonnet-4</code>,{' '}
            <code className="m2a-mono">gemini-2.5-pro</code>, <code className="m2a-mono">dall-e-3</code>,{' '}
            <code className="m2a-mono">sora</code>, etc.) automatically map to the matching Muse capability.
            Authentication uses <code className="m2a-mono">Authorization: Bearer &lt;key&gt;</code> or{' '}
            <code className="m2a-mono">x-api-key</code> on all routes except{' '}
            <code className="m2a-mono">/healthz</code>, <code className="m2a-mono">/readyz</code>, and{' '}
            <code className="m2a-mono">/v1/media/*</code>.
          </p>
        </div>
      </div>

      <div className="m2a-panel">
        <div className="m2a-panel-header">
          <h2 className="m2a-panel-title">Endpoints</h2>
          <span className="m2a-mono m2a-muted">{baseUrl}</span>
        </div>
        <div className="m2a-table-wrap">
          <table className="m2a-table">
            <thead>
              <tr>
                <th>Method</th>
                <th>Path</th>
                <th>Description</th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <td className="m2a-mono">GET</td>
                <td className="m2a-mono">/v1/models</td>
                <td>List available Muse models</td>
              </tr>
              <tr>
                <td className="m2a-mono">POST</td>
                <td className="m2a-mono">/v1/chat/completions</td>
                <td>OpenAI Chat Completions (SSE streaming + optional thread_id)</td>
              </tr>
              <tr>
                <td className="m2a-mono">POST</td>
                <td className="m2a-mono">/v1/responses</td>
                <td>OpenAI Responses API</td>
              </tr>
              <tr>
                <td className="m2a-mono">POST</td>
                <td className="m2a-mono">/v1/messages</td>
                <td>Anthropic Messages API</td>
              </tr>
              <tr>
                <td className="m2a-mono">POST</td>
                <td className="m2a-mono">/v1/images/generations</td>
                <td>Synchronous image generation (url or b64_json)</td>
              </tr>
              <tr>
                <td className="m2a-mono">POST / GET</td>
                <td className="m2a-mono">/v1/images/tasks[/&#123;id&#125;]</td>
                <td>Async image generation task submission &amp; polling</td>
              </tr>
              <tr>
                <td className="m2a-mono">POST / GET</td>
                <td className="m2a-mono">/v1/videos[/&#123;id&#125;]</td>
                <td>Submit and poll async video generation task</td>
              </tr>
              <tr>
                <td className="m2a-mono">GET / POST</td>
                <td className="m2a-mono">/v1/approvals[/decide]</td>
                <td>List and decide pending Muse agent tool approvals</td>
              </tr>
              <tr>
                <td className="m2a-mono">POST</td>
                <td className="m2a-mono">/v1/threads/&#123;thread_id&#125;/rename</td>
                <td>Rename an existing Muse conversation thread</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <div className="m2a-grid-2">
        <div className="m2a-stack">
          <h2 className="m2a-panel-title">Chat Completions (cURL)</h2>
          <CodeBlock label="bash" code={curlChat} />
        </div>
        <div className="m2a-stack">
          <h2 className="m2a-panel-title">OpenAI Python SDK</h2>
          <CodeBlock label="python" code={pythonSdk} />
        </div>
      </div>

      <div className="m2a-grid-2">
        <div className="m2a-stack">
          <h2 className="m2a-panel-title">Image Generation (cURL)</h2>
          <CodeBlock label="bash" code={imageCurl} />
        </div>
        <div className="m2a-stack">
          <h2 className="m2a-panel-title">Async Video Generation (cURL)</h2>
          <CodeBlock label="bash" code={videoCurl} />
        </div>
      </div>

      <div className="m2a-stack">
        <h2 className="m2a-panel-title">Anthropic Messages API</h2>
        <CodeBlock label="bash" code={anthropicCurl} />
      </div>

      <div className="m2a-grid-2">
        <div className="m2a-stack">
          <h2 className="m2a-panel-title">Outbound Webhook Payload</h2>
          <CodeBlock label="json" code={webhookPayload} />
        </div>
        <div className="m2a-stack">
          <h2 className="m2a-panel-title">Webhook Secret Verification (Node.js)</h2>
          <CodeBlock label="javascript" code={webhookVerify} />
        </div>
      </div>

      <div className="m2a-panel">
        <div className="m2a-panel-header">
          <h2 className="m2a-panel-title">Client Compatibility &amp; Tool Calling Note</h2>
        </div>
        <div className="m2a-panel-body">
          <p className="m2a-muted" style={{ margin: 0, fontSize: 12.5, lineHeight: 1.6 }}>
            Standard chat, streaming, code completion, translation, summarization, image generation, and async video
            clients work out of the box. Autonomous agent modes that rely on OpenAI{' '}
            <code className="m2a-mono">tool_calls</code> / function calling are not supported because the upstream
            muse.ai web assistant refuses simulated tool-call JSON; passing a <code className="m2a-mono">tools</code>{' '}
            array will not error and will be answered as normal chat.
          </p>
        </div>
      </div>
    </div>
  );
}
