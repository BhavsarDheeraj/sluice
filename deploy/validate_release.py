"""Validate the release tar before privileged extraction. No files are executed.

A release is exactly two regular files: RELEASE (the version) and sluice (the
static binary). Links, traversal, duplicates and anything else are rejected.
"""
import sys
import tarfile
from pathlib import PurePosixPath

MEMBERS = {'RELEASE', 'sluice'}
MAX_SIZE = 128 * 1024 * 1024


def validate(path):
    seen = set()
    with tarfile.open(path, 'r:gz') as archive:
        for entry in archive:
            name = entry.name.removeprefix('./')
            parts = PurePosixPath(name).parts
            if not entry.isfile() or name in seen or not parts or name != str(PurePosixPath(name)) or name.startswith('/') or '..' in parts or '\\' in name or '\n' in name:
                raise ValueError('release contains an unsafe or duplicate member')
            if name not in MEMBERS or entry.size > MAX_SIZE:
                raise ValueError('release contains unexpected files or exceeds limits')
            seen.add(name)
    if seen != MEMBERS:
        raise ValueError('release binary or version is missing')


if __name__ == '__main__':
    try:
        validate(sys.argv[1])
    except (ValueError, tarfile.TarError, OSError) as error:
        print('invalid release:', error, file=sys.stderr)
        sys.exit(1)
