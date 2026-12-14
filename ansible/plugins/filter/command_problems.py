# Copyright: the Upkeep maintainers. Licensed as the rest of the collection.
"""The filter kabsdk.upkeep.command_problems: every job name and part of a command that Ansible made into something else.

Ansible reads variables as YAML 1.1, which turns some unquoted words into other values: 22:00 into 1320, 0755 into 493,
on into true, ~ into null. A template such as "{{ port }}" gives a number too. The agent would run the result, or offer
a job by another name. This filter finds them, so the role can refuse the config and say which to quote.
"""

import datetime

DOCUMENTATION = r"""
name: command_problems
author: Upkeep maintainers
short_description: Every job name and part of a command that YAML 1.1 or a template made into something other than text
description:
  - Takes the agent's config as the role builds it, and returns one message for each job name and each part of a
    command that is a number, a boolean, a date or null instead of text, naming the field, such as
    C(jobs.patch.pre_check[0][1]). A list or a mapping is left to the agent, which says what it expects.
options:
  _input:
    description: The agent's config.
    type: dict
    required: true
"""

RETURN = r"""
_value:
  description: One message per part that isn't text; empty when every part is.
  type: list
  elements: str
"""

LISTS = ("pre_check", "post_check")  # lists of commands in a job
SINGLE = ("drain", "run", "undrain")  # one command each


WHY = "Ansible reads unquoted variables as YAML 1.1, where 22:00, 0755, on and ~ aren't text, and a template gives a "
WHY += "number as a number."


def _what(value):
    """Says what a value YAML 1.1 or a template made is, or None for text, a list or a mapping."""
    if value is None:
        return "nothing (null)"
    if isinstance(value, bool):  # before int: a bool is an int
        return "the boolean %s" % str(value).lower()
    if isinstance(value, (int, float)):
        return "the number %s" % value
    if isinstance(value, (datetime.date, datetime.datetime)):
        return "the date %s" % value
    if isinstance(value, (str, list, dict)):
        return None
    return "a value that isn't text"


def _check(field, command, out):
    if not isinstance(command, list):
        return  # the agent itself says what is wrong with a command that isn't a list
    for i, part in enumerate(command):
        what = _what(part)
        if what:
            out.append(
                "%s[%d] is %s, not text: %s Quote it as you wrote it, or end its template with | string."
                % (field, i, what, WHY)
            )


def _check_list(field, commands, out):
    if isinstance(commands, list):
        for i, command in enumerate(commands):
            _check("%s[%d]" % (field, i), command, out)


def command_problems(config):
    out = []
    for name, job in (config.get("jobs") or {}).items():
        what = _what(name)
        if what:
            out.append("jobs has a job named %s, not text: %s Quote the name." % (what, WHY))
            name = str(name)
        if not isinstance(job, dict):
            continue
        for key in LISTS:
            _check_list("jobs.%s.%s" % (name, key), job.get(key), out)
        for key in SINGLE:
            if key in job:
                _check("jobs.%s.%s" % (name, key), job[key], out)
    group = config.get("group") or {}
    if isinstance(group, dict):
        for key in ("peer_check", "shared_check"):
            _check_list("group.%s" % key, group.get(key), out)
    _check_list("checks", config.get("checks"), out)
    return out


class FilterModule:
    def filters(self):
        return {"command_problems": command_problems}
