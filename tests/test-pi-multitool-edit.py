"""Repeated multi-file, multi-turn Pi tool smoke test against GPT-6.1 Sol."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile


def run_once(pi, root, n):
    (root / "README.md").write_text(f"Chinese README test {n}.\n", encoding="utf-8")
    (root / "README.en.md").write_text(f"English README test {n}.\n", encoding="utf-8")
    prompt = (
        "Use the local tools, not prose-only reasoning. First read README.md and README.en.md. "
        "Then use the edit tool exactly once for each file: replace the exact first line in README.md "
        f"with 'Chinese README verified {n}.' and in README.en.md with 'English README verified {n}.'. "
        "Finally read both files again and report their exact contents. Do not use write."
    )
    p = subprocess.run([pi, '--model', 'copilot-365/gpt-6.1-sol', '--thinking', 'low', '--no-session',
                        '--approve', '--tools', 'read,edit', '--mode', 'json', '--print', prompt],
                       cwd=root, capture_output=True, encoding='utf-8', errors='replace', timeout=180)
    events = []
    for line in p.stdout.splitlines():
        try:
            value = json.loads(line)
        except ValueError:
            continue
        if isinstance(value, dict):
            events.append(value)
    tool_end = [e.get('assistantMessageEvent', {}) for e in events if e.get('type') == 'message_update' and e.get('assistantMessageEvent', {}).get('type') == 'toolcall_end']
    tool_names = [e.get('toolCall', {}).get('name') for e in tool_end]
    errors = [e for e in events if e.get('type') == 'error' or (e.get('type') == 'message_end' and e.get('message', {}).get('stopReason') == 'error')]
    md = (root / 'README.md').read_text(encoding='utf-8')
    en = (root / 'README.en.md').read_text(encoding='utf-8')
    ok = p.returncode == 0 and not errors and md.startswith(f'Chinese README verified {n}.') and en.startswith(f'English README verified {n}.')
    print(json.dumps({'iteration': n, 'ok': ok, 'exit': p.returncode, 'tools': tool_names,
                      'errors': len(errors), 'md': md.strip(), 'en': en.strip()}, ensure_ascii=False))
    if not ok:
        print(p.stdout[-12000:])
        print(p.stderr[-4000:])
        return False
    return True


def main():
    pi = shutil.which('pi.cmd' if os.name == 'nt' else 'pi')
    if not pi:
        raise SystemExit('Pi CLI unavailable')
    with tempfile.TemporaryDirectory(prefix='pi-multitool-') as work:
        root = Path(work)
        for n in range(1, 11):
            if not run_once(pi, root, n):
                raise SystemExit(f'FAILED iteration {n}')
    print('PASS: 10 multi-file multi-turn read/edit/read rounds')


if __name__ == '__main__':
    main()
