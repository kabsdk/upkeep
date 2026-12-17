# Copyright: the Upkeep maintainers. Licensed as the rest of the collection.
"""The filter kabsdk.upkeep.command_problems: every name and part of a command that Ansible made into something else.

Ansible reads variables as YAML 1.1, which turns some unquoted words into other values: 22:00 into 1320, 0755 into 493,
on into true, ~ into null. A template such as "{{ port }}" gives a number too. The agent would run the result, or offer
a job by another name. This filter finds them, so the role can refuse the config and say which to quote.
"""

import datetime
import re

DOCUMENTATION = r"""
name: command_problems
author: Upkeep maintainers
short_description: Every name and part of a command that YAML 1.1 or a template made into something other than text
description:
  - Takes the agent's config as the role builds it, and returns one message for each job or step name and each part of
    a command that is a number, a boolean, a date or null instead of text, naming the field, such as
    C(jobs.patch.steps[pre-check].run[1]). A list or a mapping is left to the agent, which says what it expects.
  - Also one for each key of a job, its remote_limit or a step that is default(omit).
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

LIST = (list, tuple)  # Jinja's product and zip give tuples, which reach the config as lists
STEP = re.compile(r"[a-z][a-z0-9-]{0,31}\Z")

WHY = "Ansible reads unquoted variables as YAML 1.1, where 22:00, 0755, on and ~ aren't text, and a template gives a "
WHY += "number as a number."


def _what(value):
    """Says what a value YAML 1.1 or a template made is, or None for text, a list, a mapping or no value."""
    if isinstance(value, bool):  # before int: a bool is an int
        return "the boolean %s" % str(value).lower()
    if isinstance(value, (int, float)):
        return "the number %s" % value
    if isinstance(value, (datetime.date, datetime.datetime)):
        return "the date %s" % value
    if value is None or isinstance(value, (str, list, tuple, dict)):
        return None
    return "a value that isn't text"


def _omitted(value):
    """Says whether a value is default(omit), which only works for a module's own options."""
    return type(value).__name__.lower().lstrip("_").startswith("omit") or (
        isinstance(value, str) and value.startswith("__omit_place_holder__")
    )


def _text(field, value, out, advice="Quote it."):
    """Reports a value that has to be text and isn't."""
    if value is None:
        out.append("%s has no value; give one, or leave it out." % field)
        return
    what = _what(value)
    if what:
        out.append("%s is %s, not text: %s %s" % (field, what, WHY, advice))


def _check(field, command, out):
    if not isinstance(command, LIST):
        return  # the agent itself says what is wrong with a command that isn't a list
    for i, part in enumerate(command):
        _text("%s[%d]" % (field, i), part, out, "Quote it as you wrote it, or end its template with | string.")


def _check_list(field, commands, out):
    if isinstance(commands, LIST):
        for i, command in enumerate(commands):
            _check("%s[%d]" % (field, i), command, out)


def _check_omitted(field, mapping, out):
    """Reports each key that is default(omit), and returns them."""
    omitted = [key for key, value in mapping.items() if _omitted(value)]
    for key in omitted:
        out.append(
            "%s.%s is default(omit), which only works in a task's own options. Add the key with combine, only when "
            "there is a value." % (field, key)
        )
    return omitted


def _check_step(field, step, out):
    omitted = _check_omitted(field, step, out)
    for key in ("name", "undo"):
        if key in step and key not in omitted:
            _text("%s.%s" % (field, key), step[key], out)
    run = step.get("run")
    if not isinstance(run, LIST):
        return
    if run and isinstance(run[0], LIST):  # a list of commands; otherwise one command
        _check_list(field + ".run", run, out)
    else:
        _check(field + ".run", run, out)


def _check_steps(field, steps, out):
    """Names each step as the agent does: by its name, or by its place when that isn't a name of its own."""
    seen = set()
    for i, step in enumerate(steps):
        if not isinstance(step, dict):
            continue
        name = step.get("name")
        if isinstance(name, str) and STEP.match(name) and name not in seen:
            seen.add(name)
            i = name
        _check_step("%s[%s]" % (field, i), step, out)


def command_problems(config):
    out = []
    jobs = config.get("jobs") or {}
    if not isinstance(jobs, dict):
        out.append("jobs is not a mapping of each job's name to its steps. On the command line, -e takes JSON.")
        jobs = {}
    for name, job in jobs.items():
        if name is None or _what(name):
            out.append(
                "jobs has a job named %s, not text: %s Quote the name." % (_what(name) or "nothing (null)", WHY)
            )
            name = str(name)
        if not isinstance(job, dict):
            continue
        _check_omitted("jobs.%s" % name, job, out)
        if isinstance(job.get("remote_limit"), dict):
            _check_omitted("jobs.%s.remote_limit" % name, job["remote_limit"], out)
        if isinstance(job.get("steps"), LIST):
            _check_steps("jobs.%s.steps" % name, job["steps"], out)
    group = config.get("group") or {}
    if isinstance(group, dict):
        if "name" in group:
            _text("group.name", group["name"], out)
        for key in ("peer_check", "shared_check"):
            _check_list("group.%s" % key, group.get(key), out)
    _check_list("checks", config.get("checks"), out)
    return out


class FilterModule:
    def filters(self):
        return {"command_problems": command_problems}
