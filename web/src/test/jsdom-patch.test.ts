import { afterEach, expect, it } from 'vitest';

// Covers web/patches/jsdom@29.1.1.patch. Delete both when jsdom is upgraded.
afterEach(() => document.body.replaceChildren());

it('inherits colors through elements that set none', () => {
  document.body.innerHTML = '<div style="color: red"><div><div><span></span></div></div></div>'
    + '<svg style="fill: red"><g><g><path></path></g></g></svg>';
  expect(getComputedStyle(document.querySelector('span')!).color).toBe('rgb(255, 0, 0)');
  expect(getComputedStyle(document.querySelector('path')!).fill).toBe('rgb(255, 0, 0)');
});

it('reads an unset custom property below many nested elements', () => {
  // Without the patch the work doubles with each level, so this never finishes.
  let element = document.body;
  for (let depth = 0; depth < 40; depth++) element = element.appendChild(document.createElement('div'));
  expect(getComputedStyle(element).getPropertyValue('--not-set')).toBe('');
});
