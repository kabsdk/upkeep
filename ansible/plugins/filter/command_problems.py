# Copyright: the Upkeep maintainers. Licensed as the rest of the collection.
"""The filter kabsdk.upkeep.command_problems: every part of a command in an agent's config that isn't text.

Ansible reads variables as YAML 1.1, which turns some unquoted words into other values: 22:00 into 1320, 0755 into 493,
on into true, ~ into null. The agent would run the result. This filter finds them, so the role can refuse the config
and say which part to quote.
"""

DOCUMENTATION = r"""
name: command_problems
author: Upkeep maintainers
short_description: Every part of a command in an agent's config that isn't text
description:
  - Takes the agent's config as the role builds it, and returns one message for each part of a command that isn't a
    string, naming the field, such as C(jobs.patch.pre_check[0][1]).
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


def _check(field, command, out):
    if not isinstance(command, list):
        return  # the agent itself says what is wrong with a command that isn't a list
    for i, part in enumerate(command):
        if isinstance(part, str):
            continue
        if part is None:
            what = "nothing (null)"
        elif isinstance(part, bool):  # before int: a bool is an int
            what = "the boolean %s" % str(part).lower()
        elif isinstance(part, (int, float)):
            what = "the number %s" % part
        elif isinstance(part, list):
            what = "a list"
        elif isinstance(part, dict):
            what = "a mapping"
        else:
            what = "a value that isn't text"
        out.append(
            "%s[%d] is %s, not text: Ansible reads unquoted variables as YAML 1.1, where 22:00, 0755, on and ~ "
            "aren't text. Quote it as you wrote it." % (field, i, what)
        )


def _check_list(field, commands, out):
    if isinstance(commands, list):
        for i, command in enumerate(commands):
            _check("%s[%d]" % (field, i), command, out)


def command_problems(config):
    out = []
    for name, job in (config.get("jobs") or {}).items():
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
