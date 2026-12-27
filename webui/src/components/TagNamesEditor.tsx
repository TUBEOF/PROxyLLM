import { IconClose, IconPlus } from '../icons';

// TagNamesEditor: a provider's additional model-ID prefixes. A request for
// "<name>/<model>" routes exactly like the provider's own tag, so the list is
// capped at the server's eight. Empty draft rows are dropped on save by the
// page, the server validates the shape.

const MAX_TAG_NAMES = 8;

// tagNamesChangeWarning describes what saving a draft would break, or null
// when the draft only adds names. A name that disappears from the list stops
// routing: the models it addressed stay reachable under the main tag.
export function tagNamesChangeWarning(
  before: string[],
  after: string[],
  tag: string,
): string | null {
  const removed = before.filter((name) => !after.includes(name));
  if (removed.length === 0) return null;
  const added = after.filter((name) => !before.includes(name));
  const quoted = removed.map((name) => `"${name}"`).join(', ');
  const consequence =
    removed.length === 1
      ? `The name ${quoted} stops routing: clients still calling it get a model-not-found error until they use ${tag}/<model>.`
      : `The ${removed.length} names ${quoted} stop routing: clients still calling them get a model-not-found error until they use ${tag}/<model>.`;
  if (added.length === 0) return consequence;
  const additions =
    added.length === 1
      ? `The new name "${added[0] ?? ''}" routes like ${tag}.`
      : `The ${added.length} new names route like ${tag}.`;
  return `${consequence} ${additions}`;
}

interface TagNamesEditorProps {
  value: string[];
  onChange: (next: string[]) => void;
  disabled?: boolean;
}

export default function TagNamesEditor({ value, onChange, disabled = false }: TagNamesEditorProps) {
  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
      {value.map((name, i) => (
        <div key={i} style={{ display: 'flex', gap: 6, alignItems: 'center' }}>
          <input
            className="input mono"
            style={{ flex: 1 }}
            type="text"
            value={name}
            disabled={disabled}
            spellCheck={false}
            placeholder="name (e.g. ax)"
            aria-label={`Additional name ${i + 1}`}
            onChange={(e) => onChange(value.map((n, j) => (j === i ? e.target.value : n)))}
          />
          <button
            type="button"
            className="btn btn-danger btn-sm"
            disabled={disabled}
            aria-label={`Remove additional name ${i + 1}`}
            onClick={() => onChange(value.filter((_, j) => j !== i))}
          >
            <IconClose width="14" height="14" />
          </button>
        </div>
      ))}
      <div>
        <button
          type="button"
          className="btn btn-sm"
          disabled={disabled || value.length >= MAX_TAG_NAMES}
          onClick={() => onChange([...value, ''])}
        >
          <IconPlus width="14" height="14" />
          Add name
        </button>
      </div>
    </div>
  );
}
