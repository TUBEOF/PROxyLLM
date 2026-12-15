import { useMemo, useState } from 'react';
import { Link } from 'react-router-dom';
import { apiCall } from '../api';
import type { Provider, ProvidersResponse, ProviderTypesResponse } from '../types';
import { CONFIG_LIVE_MS, EmptyState, ErrorNote, PageHead, useLiveData } from '../hooks';
import { LiveBadge } from '../components/LiveBadge';
import { Drawer, ConfirmDialog } from '../components/Overlays';
import CustomProviderForm from '../components/CustomProviderForm';

// Providers (ADR-009): every supported provider type is a card — its
// accounts, its connection state, and a click into the per-type settings
// page. No JSON editing anywhere: the settings page renders forms from the
// catalog the server ships. The old table+textarea drawer is gone.
//
// Custom providers are cards of their own: each OpenAI-compatible endpoint
// is one provider (its row config carries the endpoint, its tag groups the
// keys), so the catalogue does not list the shared custom-openai type.

function providerConfig(p: Provider): Record<string, unknown> {
  return p.config !== null && typeof p.config === 'object' && !Array.isArray(p.config)
    ? (p.config as Record<string, unknown>)
    : {};
}

function stringField(config: Record<string, unknown>, key: string): string {
  const value = config[key];
  return typeof value === 'string' ? value : '';
}

function initials(name: string): string {
  const words = name.trim().split(/\s+/).filter(Boolean);
  if (words.length === 0) return '?';
  return words
    .slice(0, 2)
    .map((w) => w[0]?.toUpperCase() ?? '')
    .join('');
}

interface CustomCard {
  id: string;
  name: string;
  endpoint: string;
  logo: string;
  keys: number;
}

export default function Providers() {
  const { data: catalog, loading, error, updatedAt } = useLiveData<ProviderTypesResponse>(
    (signal) => apiCall<ProviderTypesResponse>('GET', '/api/admin/provider-types', undefined, signal),
    CONFIG_LIVE_MS,
  );
  const { data: providersData, reload: reloadProvidersList } = useLiveData<ProvidersResponse>(
    (signal) => apiCall<ProvidersResponse>('GET', '/api/admin/providers', undefined, signal),
    CONFIG_LIVE_MS,
  );
  const [addingCustom, setAddingCustom] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState<Provider | null>(null);

  const counts = useMemo(() => {
    const byType = new Map<string, { total: number }>();
    for (const p of providersData?.providers ?? []) {
      const cur = byType.get(p.type) ?? { total: 0 };
      cur.total += 1;
      byType.set(p.type, cur);
    }
    return byType;
  }, [providersData]);

  // One card per custom provider: rows of the same tag are its keys. A row
  // without a tag is its own provider rather than merging.
  const customCards = useMemo(() => {
    const groups = new Map<string, CustomCard>();
    for (const p of providersData?.providers ?? []) {
      if (p.type !== 'custom-openai') continue;
      const cfg = providerConfig(p);
      const tag = stringField(cfg, 'tag');
      const groupKey = tag === '' ? p.id : tag;
      const existing = groups.get(groupKey);
      if (existing !== undefined) {
        existing.keys += 1;
        continue;
      }
      groups.set(groupKey, {
        id: p.id,
        name: p.name,
        endpoint: stringField(cfg, 'base_url'),
        logo: stringField(cfg, 'logo'),
        keys: 1,
      });
    }
    return [...groups.values()];
  }, [providersData]);

  // Stored accounts whose type the catalog no longer lists (a pre-v2 row):
  // the migration guide says "delete the row in the console" — so the
  // console must offer a delete path, not hide the data (honest-UI rule).
  // custom-openai is deliberately out of the catalog and is represented by
  // the provider cards above, not by the removed-types table.
  const removed = useMemo(
    () =>
      (providersData?.providers ?? []).filter(
        (p) => p.type !== 'custom-openai' && !catalog?.types.some((t) => t.type === p.type),
      ),
    [providersData, catalog],
  );

  // Deleting a provider row takes its models and credentials with it; the
  // accounts of the same type are the only count this page already holds.
  const siblingAccounts =
    confirmDelete === null
      ? 0
      : (providersData?.providers ?? []).filter(
          (p) => p.type === confirmDelete.type && p.id !== confirmDelete.id,
        ).length;

  const head = (
    <PageHead
      title="Providers"
      sub="Every supported provider type. Add accounts per type — routing spreads requests over them."
      actions={
        <>
          <LiveBadge updatedAt={updatedAt} intervalMs={CONFIG_LIVE_MS} />
          <button type="button" className="btn btn-primary btn-sm" onClick={() => setAddingCustom(true)}>
            Add custom provider
          </button>
          <Link className="btn btn-ghost btn-sm" to="/setup">
            Setup wizard
          </Link>
        </>
      }
    />
  );
  if (error !== null) {
    return (
      <>
        {head}
        <div className="canvas">
          <div className="w-full"><ErrorNote message={error} /></div>
        </div>
      </>
    );
  }
  if (loading || catalog === null) {
    return (
      <>
        {head}
        <div className="canvas">
          <div className="w-full">
            <EmptyState title="Loading providers" body="Fetching the provider catalog." />
          </div>
        </div>
      </>
    );
  }

  return (
    <>
      {head}
      <div className="canvas">
        <div
          className="w-full"
          style={{ display: 'grid', gap: 16, gridTemplateColumns: 'repeat(auto-fill, minmax(280px, 1fr))' }}
        >
          {catalog.types.map((t) => {
            const count = counts.get(t.type)?.total ?? 0;
            return (
              <Link
                key={t.type}
                to={`/providers/${encodeURIComponent(t.type)}`}
                className="widget provider-type-card"
              >
                <div className="type-head">
                  <h3 className="title">{t.label}</h3>
                  {count > 0 ? (
                    <span className="badge up type-count">
                      <span className="b-dot" />
                      {count} {count === 1 ? 'account' : 'accounts'}
                    </span>
                  ) : (
                    <span className="badge paused type-count">
                      <span className="b-dot" />
                      No accounts
                    </span>
                  )}
                </div>
                <p className="type-desc">{t.description}</p>
                <span className="mono hint type-auth">
                  {t.auth === 'oauth' ? 'OAuth device sign-in' : 'API key'}
                </span>
              </Link>
            );
          })}
          {customCards.map((c) => (
            <Link
              key={c.id}
              to={`/providers/custom/${encodeURIComponent(c.id)}`}
              className="widget provider-type-card"
            >
              <div className="type-head">
                <span className="provider-logo" aria-hidden="true">
                  {c.logo !== '' ? c.logo : initials(c.name)}
                </span>
                <h3 className="title">{c.name}</h3>
                <span className="badge up type-count">
                  <span className="b-dot" />
                  {c.keys} {c.keys === 1 ? 'key' : 'keys'}
                </span>
              </div>
              <p className="type-desc mono">{c.endpoint !== '' ? c.endpoint : 'Endpoint not set'}</p>
              <span className="mono hint type-auth">Custom OpenAI-compatible</span>
            </Link>
          ))}
        </div>
        {removed.length > 0 && (
          <div style={{ marginTop: 16 }}>
            <h3 className="title" style={{ marginBottom: 8 }}>
              Removed provider types
            </h3>
            <p className="hint" style={{ marginTop: 0 }}>
              These accounts use a provider type this version no longer
              supports. Delete them here — their model rows go with them.
            </p>
            <div className="table-wrap">
              <div className="table-scroll">
                <table className="table">
                  <thead>
                    <tr>
                      <th>Type</th>
                      <th>Name</th>
                      <th>ID</th>
                      <th />
                    </tr>
                  </thead>
                  <tbody>
                    {removed.map((p) => (
                      <tr key={p.id}>
                        <td>{p.type}</td>
                        <td className="primary">{p.name}</td>
                        <td className="mono">{p.id}</td>
                        <td>
                          <button
                            type="button"
                            className="btn btn-danger btn-sm"
                            onClick={() => setConfirmDelete(p)}
                            aria-label={`Delete removed-type account ${p.name}`}
                          >
                            Delete
                          </button>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </div>
          </div>
        )}
      </div>

      {confirmDelete !== null && (
        <ConfirmDialog
          title="Delete provider"
          body={`Delete ${confirmDelete.name} (${confirmDelete.id})? Its model rows and its stored credentials are deleted with it.${
            siblingAccounts === 0
              ? ` It is the only account of type ${confirmDelete.type}.`
              : ` ${siblingAccounts} other ${siblingAccounts === 1 ? 'account' : 'accounts'} of type ${confirmDelete.type} ${siblingAccounts === 1 ? 'stays' : 'stay'} untouched.`
          } Routing rules that name it stop resolving, and model fallback links that point at its models stop resolving.`}
          onCancel={() => setConfirmDelete(null)}
          onConfirm={() => {
            const provider = confirmDelete;
            setConfirmDelete(null);
            void apiCall('DELETE', `/api/admin/providers/${encodeURIComponent(provider.id)}`)
              .then(() => reloadProvidersList())
              .catch(() => undefined);
          }}
        />
      )}

      {addingCustom && (
        <Drawer
          title="Add custom provider"
          onClose={() => setAddingCustom(false)}
          footer={
            <button type="button" className="btn btn-secondary" onClick={() => setAddingCustom(false)}>
              Cancel
            </button>
          }
        >
          <CustomProviderForm
            onCreated={() => {
              setAddingCustom(false);
              reloadProvidersList();
            }}
          />
        </Drawer>
      )}
    </>
  );
}