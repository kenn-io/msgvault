import { Setting } from '@kenn-io/kit-ui';

type Position = 'below' | 'right';

/**
 * Where the reader opens, under the list or beside it. The Display menu sets it
 * and the message list reads it; the choice outlives the page in browser storage.
 */
class ReaderPosition {
  #setting = new Setting<Position>('msgvault.reading-pane.position', 'below', {
    parse: (text) => text === 'below' || text === 'right' ? text : undefined
  });

  get value(): 'below' | 'right' {
    return this.#setting.value;
  }

  set(value: 'below' | 'right'): void {
    this.#setting.set(value);
  }
}

export const readerPosition = new ReaderPosition();
