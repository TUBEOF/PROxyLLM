import { FormEvent, useState } from 'react';
import { apiCall } from '../api';
import { useMutation } from '../hooks';
import type { CustomProviderCreatedResponse, Provider } from '../types';

// The custom-provider form (Providers page and setup wizard): name, endpoint,
// key, logo, tag and the four capability pins. The endpoint belongs to this
// provider — it is stored in the provider row's own config, so every custom
// provider can point at a different upstream.

export const CUSTOM_PROVIDER_CAPABILITIES = ['streaming', 'tools', 'vision', 'thinking'] as const;
type Capability = (typeof CUSTOM_PROVIDER_CAPABILITIES)[number];

const CAPABILITY_LABELS: Record<Capability, string> = {
  streaming: 'Streaming',
  tools: 'Tools',
  vision: 'Images',
  thinking: 'Thinking',
};

// slugTag mirrors the server's derivation: lowercase letters, digits and
// hyphens. The operator can edit the result before saving.
function slugTag(name: string): string {
  const tag = name
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 64)
    .replace(/-+$/, '');
  return tag === '' ? 'custom' : tag;
}

export interface CustomProviderFormProps {
  onCreated: (provider: Provider) => void;
  submitLabel?: string;
}

export default function CustomProviderForm({ onCreated, submitLabel = 'Add provider' }: CustomProviderFormProps) {
  const [name, setName] = useState('');
  const [endpoint, setEndpoint] = useState('');
  const [apiKey, setApiKey] = useState('');
  const [logo, setLogo] = useState('');
  const [tag, setTag] = useState('');
  const [tagTouched, setTagTouched] = useState(false);
  const [capabilities, setCapabilities] = useState<Record<Capability, boolean>>({
    streaming: true,
    tools: true,
    vision: false,
    thinking: false,
  });
  const [formError, setFormError] = useState<string | null>(null);
  const create = useMutation();

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (name.trim() === '') {
      setFormError('Name is required');
      return;
    }
    if (endpoint.trim() === '') {
      setFormError('Endpoint is required');
      return;
    }
    setFormError(null);
    const created = await create.run(() =>
      apiCall<CustomProviderCreatedResponse>('POST', '/api/admin/custom-providers', {
        name: name.trim(),
        endpoint: endpoint.trim(),
        api_key: apiKey === '' ? undefined : apiKey,
        logo: logo.trim(),
        tag: tag.trim() === '' ? slugTag(name) : tag.trim(),
        capabilities,
      }),
    );
    if (created === null) return;
    onCreated(created.provider);
  };

  return (
    <form className="form" onSubmit={submit}>
      {(formError ?? create.error) !== null && (
        <p role="alert" className="form-note">
          {formError ?? create.error}
        </p>
      )}
      <div className="field">
        <label htmlFor="cp-name">Name</label>
        <input
          id="cp-name"
          className="input"
          type="text"
          value={name}
          onChange={(e) => {
            setName(e.target.value);
            if (!tagTouched) setTag(slugTag(e.target.value));
          }}
          placeholder="e.g. My inference server"
          required
        />
        <span className="hint">What the provider card and the model list call this provider.</span>
      </div>
      <div className="field">
        <label htmlFor="cp-endpoint">Endpoint</label>
        <input
          id="cp-endpoint"
          className="input mono"
          type="url"
          value={endpoint}
          onChange={(e) => setEndpoint(e.target.value)}
          placeholder="https://api.example.com/v1"
          required
        />
        <span className="hint">
          The OpenAI-compatible root including the version prefix; chat requests go to its /chat/completions.
        </span>
      </div>
      <div className="field">
        <label htmlFor="cp-key">API key</label>
        <input
          id="cp-key"
          className="input mono"
          type="password"
          value={apiKey}
          onChange={(e) => setApiKey(e.target.value)}
          autoComplete="off"
        />
        <span className="hint">
          Optional. Stored encrypted on the server and never shown again — leave it empty for an auth-free endpoint.
        </span>
      </div>
      <div className="form-row">
        <div className="field">
          <label htmlFor="cp-logo">Logo</label>
          <input
            id="cp-logo"
            className="input"
            type="text"
            value={logo}
            onChange={(e) => setLogo(e.target.value)}
            placeholder="e.g. MI"
          />
          <span className="hint">A short mark shown on the card. Empty uses the name&apos;s initials.</span>
        </div>
        <div className="field">
          <label htmlFor="cp-tag">Tag</label>
          <input
            id="cp-tag"
            className="input mono"
            type="text"
            value={tag}
            onChange={(e) => {
              setTag(e.target.value);
              setTagTouched(true);
            }}
            placeholder="my-inference-server"
          />
          <span className="hint">Derived from the name; the model-ID prefix and the group its keys share. Fixed once saved.</span>
        </div>
      </div>
      <fieldset className="fieldset">
        <legend>Capabilities</legend>
        <p className="hint" style={{ marginTop: 0 }}>
          What this upstream actually speaks. Routing only sends a request here when the model needs nothing more.
        </p>
        {CUSTOM_PROVIDER_CAPABILITIES.map((capability) => (
          <label className="check" key={capability}>
            <input
              type="checkbox"
              checked={capabilities[capability]}
              onChange={(e) => setCapabilities((c) => ({ ...c, [capability]: e.target.checked }))}
            />
            <span className="cbox" />
            <span>{CAPABILITY_LABELS[capability]}</span>
          </label>
        ))}
      </fieldset>
      <div className="form-actions">
        <button type="submit" className="btn btn-primary" disabled={create.pending}>
          {create.pending ? 'Saving…' : submitLabel}
        </button>
      </div>
    </form>
  );
}
