/// <reference types="vite/client" />
import { render } from 'preact';
import './styles/ui.css';
import './styles/screens.css';
import { App } from './ui/App';
import { httpEngine } from './http-engine';
import { reportPage } from './debug';

// Only make debug builds with this mode; everywhere else the line is gone.
if (import.meta.env.MODE === 'debug') reportPage();

render(<App engine={httpEngine()} />, document.getElementById('root')!);
