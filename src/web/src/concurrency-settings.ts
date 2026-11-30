type TurnLimit = {capacity:number; default_capacity:number; configured:boolean};

const endpoint = '/api/concurrency/settings';
let section: HTMLElement | null = null;
let visible = false;
let saved: TurnLimit | null = null;
let draft = '';
let unsupported = false;
let loading = false;
let saving = false;
let feedback = '';
let failed = false;

const formValue = (settings:TurnLimit) => settings.configured ? String(settings.capacity) : '';

export function concurrencySettingsDirty(): boolean {
  return saving || (saved !== null && draft !== formValue(saved));
}

export function mountConcurrencySettings(element: HTMLElement | null, show: boolean): void {
  const opened = show && !visible;
  section = element;
  visible = show;
  if (opened && !saved && !unsupported && !loading) void requestLimit();
  else render();
}

function render(): void {
  if (!section || !visible) return;
  const panel = section;
  panel.hidden = unsupported;
  if (unsupported) return;
  const active = document.activeElement;
  const focus = active instanceof HTMLElement && panel.contains(active) ? active.id : '';
  panel.setAttribute('aria-busy', String(loading || saving));
  panel.innerHTML = '<h2 id="parallel-turns-title">Parallel agent turns</h2>';
  if (saved) {
    panel.insertAdjacentHTML('beforeend', `<p>Current limit: <strong>${saved.capacity}</strong> · Startup default: <strong>${saved.default_capacity}</strong></p>
      <form>
        <label for="parallel-turn-limit">Turn limit</label>
        <input id="parallel-turn-limit" name="capacity" type="number" min="1" max="32" step="1" required aria-describedby="parallel-turn-help parallel-turn-tuning parallel-turn-coordination">
        <p id="parallel-turn-help" class="settings-muted">Limits how many agent jobs can run at once across Agent Chat. Start with the startup default shown above.</p>
        <p id="parallel-turn-tuning" class="settings-muted">Raise it when ready jobs are waiting for a slot and your machine and model provider can handle more. Lower it if builds, tests, or local models slow your machine down.</p>
        <p id="parallel-turn-coordination" class="settings-muted">Above the startup default, one slot is reserved for Root or a project owner. Lowering the limit lets active turns finish.</p>
        <div class="parallel-turn-actions"><button type="submit" id="save-parallel-turn-limit">${saving ? 'Saving…' : 'Save limit'}</button><button type="button" id="reset-parallel-turn-limit">Use startup default</button></div>
      </form>`);
    const form = panel.querySelector<HTMLFormElement>('form')!;
    const input = form.querySelector<HTMLInputElement>('input')!;
    const save = form.querySelector<HTMLButtonElement>('[type=submit]')!;
    const reset = form.querySelector<HTMLButtonElement>('[type=button]')!;
    input.value = draft;
    input.placeholder = String(saved.default_capacity);
    input.readOnly = saving;
    save.setAttribute('aria-disabled', String(saving));
    reset.setAttribute('aria-disabled', String(saving));
    reset.disabled = !saved.configured && !draft;
    input.oninput = () => {
      draft = input.value;
      reset.disabled = !saved?.configured && !draft;
      feedback = '';
      panel.querySelector<HTMLElement>('#parallel-turn-feedback')!.textContent = '';
    };
    form.onsubmit = event => {
      event.preventDefault();
      if (input.validity.valid) void requestLimit(input.valueAsNumber);
    };
    reset.onclick = () => void requestLimit(0);
  } else if (failed) {
    const retry = document.createElement('button');
    retry.id = 'retry-parallel-turn-limit';
    retry.textContent = 'Retry';
    retry.onclick = () => void requestLimit();
    panel.append(retry);
  }
  const status = document.createElement('p');
  status.id = 'parallel-turn-feedback';
  status.className = failed ? 'settings-error' : 'settings-muted';
  status.setAttribute('role', failed ? 'alert' : 'status');
  status.textContent = loading ? 'Loading turn limit…' : feedback;
  panel.append(status);
  if (focus) {
    const target = document.getElementById(focus);
    const destination = target instanceof HTMLButtonElement && target.disabled ? panel.querySelector('input') : target;
    destination?.focus({preventScroll:true});
  }
}

async function requestLimit(capacity?: number): Promise<void> {
  if (loading || saving) return;
  saving = capacity !== undefined;
  loading = !saving;
  failed = false;
  feedback = '';
  render();
  try {
    const options: RequestInit = {cache:'no-store', signal:AbortSignal.timeout(8000)};
    if (capacity !== undefined) {
      options.method = 'POST';
      options.body = new URLSearchParams({capacity:String(capacity)});
    }
    const response = await fetch(endpoint, options);
    if (response.status === 404 && !saving) {
      unsupported = true;
      return;
    }
    if (!response.ok) throw new Error();
    const data: TurnLimit = await response.json();
    if (!data || !Number.isSafeInteger(data.capacity) || data.capacity < 1 || !Number.isSafeInteger(data.default_capacity) || data.default_capacity < 1 || typeof data.configured !== 'boolean') throw new Error();
    saved = data;
    draft = formValue(data);
    if (saving) feedback = data.configured ? 'Turn limit saved.' : 'Startup default restored.';
  } catch {
    failed = true;
    feedback = saving ? 'Could not save the turn limit. Try again.' : 'Could not load parallel turn settings.';
  } finally {
    loading = saving = false;
    render();
  }
}
