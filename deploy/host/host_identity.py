"""Bind a host name to one installation and its durable state.

An installation identity is a random UUID that the operator's inventory assigns
to one installation on one machine. It does not name a provider, a provider
server, or an address; a provider adapter keeps its own resource identities in
separate fields. A reinstalled or replaced machine receives a new identity.
"""
from uuid import UUID, uuid4


def is_instance_id(value):
    """True for a canonical, lowercase, nonzero UUID."""
    if not isinstance(value, str) or len(value) != 36:
        return False
    try:
        parsed = UUID(value)
    except ValueError:
        return False
    return parsed.int != 0 and str(parsed) == value


def instance_id(node):
    """Read the explicit installation identity of a host configuration."""
    value = node.get('instance_id') if isinstance(node, dict) else None
    if not is_instance_id(value):
        raise ValueError('host needs a valid installation identity (a lowercase UUID in instance_id)')
    return value


def new_instance_id():
    return str(uuid4())
