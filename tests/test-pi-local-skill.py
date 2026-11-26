"""Live Pi/Gateway smoke test. Uses the configured copilot-365 provider and one temporary, read-only skill."""
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile


def main():
    pi = shutil.which('pi.cmd' if os.name == 'nt' else 'pi')
    if not pi:
        raise SystemExit('Pi CLI unavailable')
    with tempfile.TemporaryDirectory(prefix='pi-gateway-skill-') as work:
        root = Path(work)
        skill = root / 'route-smoke'
        skill.mkdir()
        (skill / 'SKILL.md').write_text(
            '---\nname: route-smoke\ndescription: Read the local routing test fixture.\n---\n'
            'Use the caller-provided read tool on probe.txt in the current working directory. '
            'Reply with exactly the file contents.\n', encoding='utf-8')
        marker = secrets.token_hex(16)
        (root / 'probe.txt').write_text(marker, encoding='ascii')
        run = subprocess.run([pi, '--model', 'copilot-365/gpt-5.6-reasoning', '--tools', 'read',
                              '--no-mcp', '--no-context-files', '--no-session', '--mode', 'json',
                              '--skill', str(skill), '--print', '/skill:route-smoke'], cwd=root,
                             capture_output=True, encoding='utf-8', errors='replace', timeout=160)
        if run.returncode:
            raise SystemExit(f'Pi exited with status {run.returncode}')
        observed = answered = False
        for line in run.stdout.splitlines():
            try:
                event = json.loads(line)
            except ValueError:
                continue
            if not isinstance(event, dict):
                continue
            if event.get('type') == 'tool_execution_end' and event.get('toolName') == 'read':
                observed |= not event.get('isError') and marker in json.dumps(event.get('result'))
            if event.get('type') == 'message_end' and event.get('message', {}).get('role') == 'assistant':
                answered = any(p.get('type') == 'text' and marker in p.get('text', '')
                               for p in event['message'].get('content', []) if isinstance(p, dict))
        if not (observed and answered):
            raise SystemExit(f'Pi skill round-trip incomplete: local read={observed}, final reply={answered}')
        print('PASS /skill:route-smoke: read returned the random fixture and Pi repeated it in the final reply')


if __name__ == '__main__':
    main()
