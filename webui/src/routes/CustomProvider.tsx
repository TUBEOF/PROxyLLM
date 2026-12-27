import { ChangeEvent, FormEvent, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useNavigate, useParams } from 'react-router-dom';
import { apiCall } from '../api';
import type {
  Account,
  CustomProviderDetailResponse,
  Model,
  ModelsResponse,
} from '../types';
import { EmptyState, ErrorNote, PageHead, useAdminData, useMutation } from '../hooks';
import { ConfirmDialog, Drawer } from '../components/Overlays';
import TagNamesEditor, { tagNamesChangeWarning } from '../components/TagNamesEditor';
import ProviderLogo from '../components/ProviderLogo';
import { IconPlus } from '../icons';

// One custom provider: its endpoint, logo, tag and capability pins live in
// the provider row's own config (not in the shared type settings), and its
// keys are the provider rows sharing the tag. The page edits the settings,
// manages the keys and shows the models those keys serve.

const CAPABILITIES = ['streaming', 'tools', 'vision', 'thinking'] as const;
type Capability = (typeof CAPABILITIES)[number];

const CAPABILITY_LABELS: Record<Capability, string> = {
  streaming: 'Streaming',
  tools: 'Tools',
  vision: 'Images',
  thinking: 'Thinking',
};

function capabilityLabel(capability: string): string {
  return CAPABILITY_LABELS[capability as Capability] ?? capability;
}

interface SettingsForm {
  name: string;
  endpoint: string;
  tag: string;
}

// readBase64 returns a picked file as bare base64 (the data-URL prefix is
// transport, not part of the upload body).
function readBase64(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result).split(',')[1] ?? '');
    reader.onerror = () => reject(reader.error ?? new Error('could not read the file'));
    reader.readAsDataURL(file);
  });
}

export default function CustomProviderPage() {
  const { id = '' } = useParams<{ id: string }>();
  const navigate = useNavigate();

  const detail = useAdminData<CustomProviderDetailResponse>(
    (signal) =>
      apiCall<CustomProviderDetailResponse>(
        'GET',
        `/api/admin/custom-providers/${encodeURIComponent(id)}`,
        undefined,
        signal,
      ),
    [id],
  );
  const modelsData = useAdminData<ModelsResponse>(
    (signal) => apiCall<ModelsResponse>('GET', '/api/admin/models', undefined, signal),
  );

  const accounts = useMemo(() => detail.data?.accounts ?? [], [detail.data]);
  const accountIds = useMemo(() => new Set(accounts.map((a) => a.id)), [accounts]);
  const models = useMemo(
    () => (modelsData.data?.models ?? []).filter((m) => accountIds.has(m.provider_id)),
    [modelsData.data, accountIds],
  );

  const [form, setForm] = useState<SettingsForm>({ name: '', endpoint: '', tag: '' });
  const [capabilities, setCapabilities] = useState<Record<Capability, boolean>>({
    streaming: true,
    tools: true,
    vision: false,
    thinking: false,
  });
  const [formError, setFormError] = useState<string | null>(null);
  const saveSettings = useMutation();

  // Additional names have their own route, so a settings save never rewrites
  // the list. A save that removes a name asks first: the old prefix stops
  // routing the moment it lands.
  const [tagNames, setTagNames] = useState<string[]>([]);
  const [tagNamesError, setTagNamesError] = useState<string | null>(null);
  const [pendingTagNames, setPendingTagNames] = useState<{ names: string[]; warning: string } | null>(null);
  const saveTagNames = useMutation();

  // Seed the form once the detail lands; a reload after a settings save must
  // not overwrite what the operator is typing.
  const seeded = useRef<string | null>(null);
  useEffect(() => {
    if (detail.data === null || detail.loading || seeded.current === id) return;
    const settings = detail.data.settings;
    setForm({
      name: detail.data.provider.name,
      endpoint: settings.endpoint,
      tag: settings.tag,
    });
    setCapabilities({
      streaming: settings.capabilities.streaming === true,
      tools: settings.capabilities.tools === true,
      vision: settings.capabilities.vision === true,
      thinking: settings.capabilities.thinking === true,
    });
    setTagNames(settings.tag_names ?? []);
    seeded.current = id;
  }, [id, detail.data, detail.loading]);

  const submitSettings = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      if (form.name.trim() === '') {
        setFormError('Name is required');
        return;
      }
      if (form.endpoint.trim() === '') {
        setFormError('Endpoint is required');
        return;
      }
      setFormError(null);
      const ok = await saveSettings.run(() =>
        apiCall('PUT', `/api/admin/custom-providers/${encodeURIComponent(id)}`, {
          name: form.name.trim(),
          endpoint: form.endpoint.trim(),
          tag: form.tag.trim(),
          // The text logo is a legacy fallback with no editor here; carry it
          // across the save so an existing mark is not dropped.
          logo: detail.data?.settings.logo ?? '',
          capabilities,
        }),
      );
      if (ok !== null) detail.reload();
    },
    [form, capabilities, id, saveSettings, detail],
  );

  // The card image: uploaded on pick (its own route, so the settings save
  // stays a plain JSON write) and served back by the authenticated logo
  // route. A refusal (format, size) lands in the mutation's error note.
  const uploadLogo = useMutation();
  const removeLogo = useMutation();

  const uploadLogoFile = useCallback(
    async (e: ChangeEvent<HTMLInputElement>) => {
      const file = e.target.files?.[0];
      // Let the operator pick the same file again after a refusal.
      e.target.value = '';
      if (file === undefined) return;
      const ok = await uploadLogo.run(async () =>
        apiCall('POST', `/api/admin/custom-providers/${encodeURIComponent(id)}/logo`, {
          data: await readBase64(file),
        }),
      );
      if (ok !== null) detail.reload();
    },
    [id, uploadLogo, detail],
  );

  const removeLogoImage = useCallback(async () => {
    const ok = await removeLogo.run(() =>
      apiCall('DELETE', `/api/admin/custom-providers/${encodeURIComponent(id)}/logo`),
    );
    if (ok !== null) detail.reload();
  }, [id, removeLogo, detail]);

  // Additional names: their own route, so the settings save and the name list
  // cannot overwrite each other.
  const saveTagNamesNow = useCallback(
    async (names: string[]) => {
      setTagNamesError(null);
      const ok = await saveTagNames.run(() =>
        apiCall('PUT', `/api/admin/custom-providers/${encodeURIComponent(id)}/tag-names`, {
          tag_names: names,
        }),
      );
      if (ok !== null) {
        setTagNames(names);
        detail.reload();
      }
    },
    [id, saveTagNames, detail],
  );

  const submitTagNames = useCallback(
    (e: FormEvent) => {
      e.preventDefault();
      // Empty rows are not-yet-typed drafts; the server refuses empty names.
      const names = tagNames.map((name) => name.trim()).filter((name) => name !== '');
      const warning = tagNamesChangeWarning(detail.data?.settings.tag_names ?? [], names, form.tag);
      if (warning !== null) {
        setPendingTagNames({ names, warning });
        return;
      }
      void saveTagNamesNow(names);
    },
    [tagNames, detail.data, form.tag, saveTagNamesNow],
  );

  // Additional keys: one provider row per key, all sharing this provider's
  // endpoint and tag.
  const [addingKey, setAddingKey] = useState(false);
  const [keyName, setKeyName] = useState('');
  const [keyValue, setKeyValue] = useState('');
  const [keyError, setKeyError] = useState<string | null>(null);
  const addKey = useMutation();

  const openAddKey = useCallback(() => {
    setKeyName('');
    setKeyValue('');
    setKeyError(null);
    addKey.clearError();
    setAddingKey(true);
  }, [addKey]);

  const closeAddKey = useCallback(() => {
    setAddingKey(false);
    setKeyError(null);
    addKey.clearError();
  }, [addKey]);

  const submitKey = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      setKeyError(null);
      const created = await addKey.run(() =>
        apiCall('POST', `/api/admin/custom-providers/${encodeURIComponent(id)}/accounts`, {
          name: keyName.trim(),
          api_key: keyValue === '' ? undefined : keyValue,
        }),
      );
      if (created === null) return;
      closeAddKey();
      detail.reload();
    },
    [id, keyName, keyValue, addKey, closeAddKey, detail],
  );

  const [confirmDelete, setConfirmDelete] = useState<Account | null>(null);

  const toggleAccount = useCallback(
    async (account: Account, enabled: boolean) => {
      const ok = await addKey.run(() =>
        apiCall('PUT', `/api/admin/providers/${encodeURIComponent(account.id)}/enabled`, { enabled }),
      );
      if (ok !== null) detail.reload();
    },
    [addKey, detail],
  );

  const removeAccount = useCallback(
    async (account: Account) => {
      const ok = await addKey.run(() =>
        apiCall('DELETE', `/api/admin/providers/${encodeURIComponent(account.id)}`),
      );
      if (ok === null) return;
      // Deleting the row this page is addressed by (or the last key) leaves
      // no URL for the group; the card on the Providers page carries the
      // surviving head.
      if (accounts.length <= 1 || account.id === detail.data?.provider.id) {
        navigate('/providers');
        return;
      }
      detail.reload();
    },
    [accounts.length, addKey, navigate, detail],
  );

  if (detail.error !== null) {
    return (
      <div className="canvas">
        <div className="w-full">
          <ErrorNote message={detail.error} />
        </div>
      </div>
    );
  }
  if (detail.loading || detail.data === null) {
    return (
      <div className="canvas">
        <div className="w-full">
          <EmptyState title="Loading provider" body="Fetching this provider's settings and keys." />
        </div>
      </div>
    );
  }

  const provider = detail.data.provider;
  const settings = detail.data.settings;
  return (
    <>
      <PageHead title={provider.name} sub="Custom OpenAI-compatible provider" />
      <div className="canvas">
        <div className="w-full" style={{ display: 'flex', flexDirection: 'column', gap: 24 }}>
          <form className="form" onSubmit={submitSettings}>
            <fieldset className="fieldset">
              <legend>Settings</legend>
              <p className="hint" style={{ marginTop: 0 }}>
                The endpoint belongs to this provider; every key below speaks it.
              </p>
              {(formError ?? saveSettings.error) !== null && (
                <p role="alert" className="form-note">
                  {formError ?? saveSettings.error}
                </p>
              )}
              <div className="field">
                <label htmlFor="cp-name">Name</label>
                <input
                  id="cp-name"
                  className="input"
                  type="text"
                  value={form.name}
                  onChange={(e) => setForm((f) => ({ ...f, name: e.target.value }))}
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="cp-endpoint">Endpoint</label>
                <input
                  id="cp-endpoint"
                  className="input mono"
                  type="url"
                  value={form.endpoint}
                  onChange={(e) => setForm((f) => ({ ...f, endpoint: e.target.value }))}
                  required
                />
                <span className="hint">The OpenAI-compatible root including the version prefix.</span>
              </div>
              <div className="form-row">
                <div className="field">
                  <label htmlFor="cp-logo">Logo</label>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
                    <ProviderLogo id={provider.id} image={settings.logo_image} logo={settings.logo} />
                    <input
                      id="cp-logo"
                      className="input"
                      type="file"
                      accept="image/png,image/jpeg,image/webp"
                      onChange={(e) => void uploadLogoFile(e)}
                      disabled={uploadLogo.pending || removeLogo.pending}
                      style={{ flex: 1, minWidth: 0 }}
                    />
                    {settings.logo_image !== '' && (
                      <button
                        type="button"
                        className="btn btn-secondary btn-sm"
                        onClick={() => void removeLogoImage()}
                        disabled={uploadLogo.pending || removeLogo.pending}
                        style={{ flexShrink: 0 }}
                      >
                        Remove image
                      </button>
                    )}
                  </div>
                  <span className="hint">
                    PNG, JPEG or WebP, up to 200 KB. Without an image the default provider mark shows.
                  </span>
                  {(uploadLogo.error ?? removeLogo.error) !== null && (
                    <p role="alert" className="form-note">
                      {uploadLogo.error ?? removeLogo.error}
                    </p>
                  )}
                </div>
                <div className="field">
                  <label htmlFor="cp-tag">Tag</label>
                  <input
                    id="cp-tag"
                    className="input mono"
                    type="text"
                    value={form.tag}
                    readOnly
                  />
                  <span className="hint">
                    The model-ID prefix and the group its keys share. Fixed once the provider is created.
                  </span>
                </div>
              </div>
              <fieldset className="fieldset">
                <legend>Capabilities</legend>
                {CAPABILITIES.map((capability) => (
                  <label className="check" key={capability}>
                    <input
                      type="checkbox"
                      checked={capabilities[capability]}
                      onChange={(e) =>
                        setCapabilities((c) => ({ ...c, [capability]: e.target.checked }))
                      }
                    />
                    <span className="cbox" />
                    <span>{CAPABILITY_LABELS[capability]}</span>
                  </label>
                ))}
              </fieldset>
              <button type="submit" className="btn btn-primary btn-sm" disabled={saveSettings.pending}>
                Save settings
              </button>
            </fieldset>
          </form>

          {/* Additional names — alternative prefixes of this provider's model
              IDs. Their own form and route, so a settings save never rewrites
              the list. */}
          <form className="form" onSubmit={submitTagNames}>
            <fieldset className="fieldset">
              <legend>Additional names</legend>
              <p className="hint" style={{ marginTop: 0 }}>
                Alternative prefixes for this provider&apos;s model IDs: a client that calls{' '}
                <span className="mono">name/{'{'}model{'}'}</span> routes exactly like{' '}
                <span className="mono">{form.tag}/{'{'}model{'}'}</span> — same models, capabilities and
                keys, and the response keeps the name the client sent. At most eight; each uses
                lowercase letters, digits and hyphens.
              </p>
              {(tagNamesError ?? saveTagNames.error) !== null && (
                <p role="alert" className="form-note">
                  {tagNamesError ?? saveTagNames.error}
                </p>
              )}
              <TagNamesEditor value={tagNames} onChange={setTagNames} disabled={saveTagNames.pending} />
              <button type="submit" className="btn btn-primary btn-sm" disabled={saveTagNames.pending}>
                Save names
              </button>
            </fieldset>
          </form>

          <div style={{ minWidth: 0 }}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 4 }}>
              <h3 style={{ margin: 0 }}>Keys</h3>
              <button
                type="button"
                className="btn btn-primary btn-sm"
                style={{ marginLeft: 'auto', flexShrink: 0 }}
                onClick={openAddKey}
              >
                <IconPlus width="14" height="14" />
                Add key
              </button>
            </div>
            <p className="hint" style={{ margin: '0 0 12px', overflowWrap: 'anywhere' }}>
              Every key below is one account of this provider; routing spreads requests over the ones in the pool.
            </p>
            {accounts.length === 0 ? (
              <EmptyState
                title="No keys yet"
                body="Add a key — it is stored encrypted and never shown again."
              />
            ) : (
              <div className="table-wrap">
                <div className="table-scroll">
                  <table className="table">
                    <thead>
                      <tr>
                        <th>Name</th>
                        <th>ID</th>
                        <th>Status</th>
                        <th>In the pool</th>
                        <th />
                      </tr>
                    </thead>
                    <tbody>
                      {accounts.map((a) => (
                        <tr key={a.id}>
                          <td className="primary">{a.name}</td>
                          <td className="mono">{a.id}</td>
                          <td>
                            {a.has_credential ? (
                              <span className="badge up">
                                <span className="b-dot" />
                                Connected
                              </span>
                            ) : (
                              <span className="badge paused">
                                <span className="b-dot" />
                                No key
                              </span>
                            )}
                          </td>
                          <td>
                            <label
                              className="toggle"
                              title={a.enabled ? 'In the pool — this key serves traffic' : 'Out of the pool'}
                            >
                              <input
                                type="checkbox"
                                checked={a.enabled}
                                onChange={(e) => void toggleAccount(a, e.target.checked)}
                                disabled={addKey.pending}
                                aria-label={`${a.name} in the pool`}
                              />
                              <span className="tswitch" />
                            </label>
                          </td>
                          <td>
                            <span className="row-actions">
                              <button
                                type="button"
                                className="btn btn-danger btn-sm"
                                onClick={() => setConfirmDelete(a)}
                              >
                                Delete
                              </button>
                            </span>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </div>
            )}
          </div>

          <div style={{ minWidth: 0 }}>
            <h3 style={{ marginTop: 0, marginBottom: 4 }}>Models</h3>
            <p className="hint" style={{ margin: '0 0 12px', overflowWrap: 'anywhere' }}>
              Models these keys serve. Add and edit them on the Models page; the sync imports what the upstream
              reports.
            </p>
            {models.length === 0 ? (
              <EmptyState
                title="No models yet"
                body="Run the model sync or add a model for one of these keys on the Models page."
              />
            ) : (
              <div className="table-wrap">
                <div className="table-scroll">
                  <table className="table">
                    <thead>
                      <tr>
                        <th>Model</th>
                        <th>Name</th>
                        <th>Capabilities</th>
                        <th>Priority</th>
                      </tr>
                    </thead>
                    <tbody>
                      {models.map((m: Model) => (
                        <tr key={m.id}>
                          <td className="mono">{m.id}</td>
                          <td className="primary">{m.name}</td>
                          <td>
                            {Object.entries(
                              (m.capabilities !== null && typeof m.capabilities === 'object'
                                ? (m.capabilities as Record<string, unknown>)
                                : {}) as Record<string, unknown>,
                            )
                              .filter(([, value]) => value === true)
                              .map(([flag]) => (
                                <span className="badge" key={flag} style={{ marginRight: 4 }}>
                                  {capabilityLabel(flag)}
                                </span>
                              ))}
                          </td>
                          <td className="num">{m.priority}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </div>
            )}
          </div>
        </div>
      </div>

      {addingKey && (
        <Drawer
          title="Add key"
          onClose={closeAddKey}
          footer={
            <>
              <button type="button" className="btn btn-secondary" onClick={closeAddKey} disabled={addKey.pending}>
                Cancel
              </button>
              <button type="submit" className="btn btn-primary" form="custom-key-form" disabled={addKey.pending}>
                Add key
              </button>
            </>
          }
        >
          <form className="form" id="custom-key-form" onSubmit={submitKey}>
            {(keyError ?? addKey.error) !== null && (
              <p role="alert" className="form-note">
                {keyError ?? addKey.error}
              </p>
            )}
            <div className="field">
              <label htmlFor="cp-key-name">Key name</label>
              <input
                id="cp-key-name"
                className="input"
                type="text"
                value={keyName}
                onChange={(e) => setKeyName(e.target.value)}
                placeholder={provider.name}
              />
              <span className="hint">A label for this key; empty uses the provider name.</span>
            </div>
            <div className="field">
              <label htmlFor="cp-key-value">API key</label>
              <input
                id="cp-key-value"
                className="input mono"
                type="password"
                value={keyValue}
                onChange={(e) => setKeyValue(e.target.value)}
                autoComplete="off"
              />
              <span className="hint">Stored encrypted; it never comes back to the browser.</span>
            </div>
          </form>
        </Drawer>
      )}

      {pendingTagNames !== null && (
        <ConfirmDialog
          title="Change additional names"
          body={pendingTagNames.warning}
          confirmLabel="Save names"
          onCancel={() => setPendingTagNames(null)}
          onConfirm={() => {
            const names = pendingTagNames.names;
            setPendingTagNames(null);
            void saveTagNamesNow(names);
          }}
        />
      )}

      {confirmDelete !== null && (
        <ConfirmDialog
          title="Delete key"
          body={`Delete ${confirmDelete.name} (${confirmDelete.id})? Its model rows go with it.`}
          onCancel={() => setConfirmDelete(null)}
          onConfirm={() => {
            const account = confirmDelete;
            setConfirmDelete(null);
            void removeAccount(account);
          }}
        />
      )}
    </>
  );
}
