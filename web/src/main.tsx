import { render } from 'preact';
import './styles/ui.css';
import './styles/app.css';
import './styles/screens.css';
import { App } from './ui/App';
import { makeEngine } from './engine';

const mount = document.getElementById('root')!;
void makeEngine().then(engine => render(<App engine={engine} />, mount)).catch(() => {
  render(<main class="boot-screen"><h1>Agent Chat</h1><p role="alert">Could not load Agent Chat. Reload to try again.</p></main>, mount);
});
