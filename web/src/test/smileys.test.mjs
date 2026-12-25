import assert from 'node:assert/strict';
import { it } from 'node:test';
import { smileys } from '../ui/smileys.ts';

it('shows typed smileys as emojis', () => {
  for (const [typed, shown] of [
    [':D', '😄'], ['nice :D', 'nice 😄'], [':-) ok', '🙂 ok'], ['haha :DDD!', 'haha 😄!'], [':))) thanks', '🙂 thanks'],
    ['(just kidding ;))', '(just kidding 😉'], ["oh no :'(", 'oh no 😢'], ['xD, really', '😆, really'], ['love it <3', 'love it ❤️'], [':D\n:P', '😄\n😛'],
  ]) assert.equal(smileys(typed), shown, typed);
});

it('leaves everything else as it was typed', () => {
  for (const text of ['at 12:30', '8) the last point', 'C:/Users and D:/Games', 'https://example.com', 'under <3 s and <3%', 'numpy <3.0', 'note:D', 'a:b :Done', 'Adobe XD'])
    assert.equal(smileys(text), text);
});
