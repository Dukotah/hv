# hv's supplementary screen rules

These are tuios.dev/harness manifests, in its own format, holding only screen
rules the bundled manifests lack. Every rule here was written against a screen
captured from the real CLI under hv (the fixtures in `../testdata/screens`,
whose headers name the CLI version), and every one reads a screen that waits on
the person before the agent can do anything: a folder-trust question, a login
or provider chooser, a yes/no question.

They are consulted only when the bundled manifest's own rules have no opinion
on a screen, so they never override what tuios says. The detect block in each
file is required by the format and is not used: hv identifies the agent with
the bundled manifests first.

Each rule is a candidate for upstreaming to tuios.dev/harness; once the bundled
manifest carries an equivalent rule, delete it here (the fixture test keeps the
screen covered either way).
