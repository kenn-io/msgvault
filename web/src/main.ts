import './styles/layers.css';
import '@kenn-io/kit-ui/theme.css';
import '@kenn-io/kit-ui/themes.css';
import '../palette.css';
import './app.css';
import { mount } from 'svelte';
import App from './App.svelte';

const target = document.getElementById('app');

if (!target) {
  throw new Error('Application mount point not found');
}

const app = mount(App, { target });

export default app;
