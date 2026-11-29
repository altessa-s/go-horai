# Task transitions

The package applies task management effects in memory. Callers check whether a
transition is allowed and persist the result with a revision fence. Schedule
calculations use the caller's clock and schedule parser or cache.

Management changes advance the configuration revision. Schedule overrides and
resets of an overridden schedule also advance the schedule revision.
Registration compares configuration fields with the previous record and
advances the schedule revision when the effective schedule changes. Request
acceptance and discard leave both revisions intact.
