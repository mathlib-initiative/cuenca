"""Remove the private maps of a head's catalog replica that no build can read.

profile_sync adds each private map that a new profile names as
/etc/cuenca/native-lake-cache/<key>/<project>/<sha256>.jsonl, on the root
disk. Only a running attempt reads these maps: it freezes the maps of the
profile that it loaded at each build call and for the inputs of its
workers, and keeps its own copies. An ended attempt never runs again, and
the controller and the cache service read their own copies. A private map
therefore goes when the current profile of its project does not name it and
no attempt of its cache key runs, except the attempt whose start runs the
sync: that attempt loads the profile after the sync ends.

The sync of each project checks and removes under the project's advance
lock, so an attempt either has its record before the check, or loads the
profile after the removal. An attempt record that cannot be read keeps the
maps of every key, because its key is not known. The external maps that the
installer places stay: every profile names them.
"""
import json
import os
from pathlib import Path
import re

from contracts import NAME
from native_cache_config import read_regular

# The attempt records of the host service (go/internal/attempt): records/<name>/
# with record.json and, after the end of the attempt, the mark "ended".
RECORDS = Path('/var/lib/cuenca/host/attempts/records')
MAX_RECORD = 1024**2
MAP = re.compile(r'([0-9a-f]{64})\.jsonl')


def running(key, starting=None, records=RECORDS):
    """True when an attempt of key other than starting has no end mark, or a record cannot be read."""
    try:
        directories = sorted(Path(records).iterdir()) if Path(records).is_dir() else []
        for directory in directories:
            if not NAME.fullmatch(directory.name) or directory.name == starting:
                continue
            record = json.loads(read_regular(directory / 'record.json', MAX_RECORD))
            if record['spec']['cache_key'] == key and not os.path.lexists(directory / 'ended'):
                return True
    except (OSError, ValueError, KeyError, TypeError, RecursionError):
        return True
    return False


def prune(directory, profile):
    """Remove the private maps of a project directory that profile does not name. Give their names."""
    named = {mapping['sha256'] for mapping in profile['mappings']}
    removed = []
    for path in sorted(Path(directory).iterdir()):
        match = MAP.fullmatch(path.name)
        if match and match.group(1) not in named and path.is_file() and not path.is_symlink():
            path.unlink()
            removed.append(path.name)
    return removed
