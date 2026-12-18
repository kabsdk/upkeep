# Copyright: the Upkeep maintainers. Licensed as the rest of the collection.
"""The filter kabsdk.upkeep.changed_since: which of a service's files changed after it started.

A service reads its program, config and certificates when it starts. A run that changed one of them and was cut off
before it restarted the service leaves it running with the old ones, and the next run sees nothing to change. This
filter finds such files, so that the role restarts the service all the same.
"""

import datetime
import re

DOCUMENTATION = r"""
name: changed_since
author: Upkeep maintainers
short_description: The files that changed after a service started
description:
  - Takes the results of ansible.builtin.stat in a loop, and returns the path of each file that is there and was
    changed more than a second after the time given.
  - The time is what C(systemctl show -p ExecMainStartTimestamp --value) prints with TZ=UTC, such as
    C(Fri 2026-12-18 09:04:39 UTC). Empty, or anything else, means that the service hasn't started, and nothing is
    returned, as starting it reads the files anyway.
options:
  _input:
    description: The results of a loop of ansible.builtin.stat.
    type: list
    elements: dict
    required: true
  started:
    description: When the service started, as systemctl shows it with TZ=UTC.
    type: str
    required: true
"""

RETURN = r"""
_value:
  description: The paths of the files that changed after the service started; empty when none did.
  type: list
  elements: str
"""

# systemctl shows the start to the second. A file written in the same second, before the start, isn't newer.
MARGIN = 1.0
STARTED = re.compile(r"\A[A-Za-z]{3} (\d{4}-\d\d-\d\d \d\d:\d\d:\d\d) UTC\Z")


def changed_since(stats, started):
    match = STARTED.match(str(started or "").strip())
    if not match:
        return []
    at = datetime.datetime.strptime(match.group(1), "%Y-%m-%d %H:%M:%S").replace(tzinfo=datetime.timezone.utc)
    since = at.timestamp() + MARGIN
    changed = []
    for result in stats or []:
        st = result.get("stat") or {}
        if st.get("exists") and float(st.get("mtime", 0)) > since:
            changed.append(st.get("path") or result.get("item"))
    return changed


class FilterModule:
    def filters(self):
        return {"changed_since": changed_since}
