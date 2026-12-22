// Package binding fills the data model of an A2UI surface from declarations, outside the model (ADR-0001 D5, D8;
// idp-host D63-11).
//
// # The rule
//
// Business data never reaches the model. The model produces only a component graph whose bindings are declarations
// ({"@path": "/revenueCents"}); it never sees a value, a row or a tool result. HOST (trusted code) calls Bind with the
// graph that validate.Validate accepted, a Spec and a Fetcher; the Binder fetches from the sources the graph needs,
// checks and projects the result, and returns the data model for updateDataModel. The Result goes to the surface
// encoder (package a2ui/agui) and from there to Workspace. It must never be placed in a model prompt, a tool result
// returned to the model, a log line that is fed back to a model, or an error message shown to one.
//
// To make that easy to keep, three things are true of this package:
//   - Result.Report holds names, counts and checked parameters, never a data value, and no value the member set;
//   - an Error's text holds source, path and field names, never a value, and does not repeat the text of the Fetcher's
//     error (that text may carry data); Unwrap gives the cause to the operator's log;
//   - nothing in the package keeps fetched data after Bind returns.
//
// # What a declaration can say
//
// The catalog (catalog/catalog.json) already fixes which paths exist and what type each has (moneyBinding,
// percentBinding, targetBinding, rowsBinding). A Spec is the trusted configuration, written by the platform and not the
// model, that says where each catalog path comes from: a named source, a field of it (or the columns of its rows), the
// parameters of the source with their types and ranges, and the equations that must hold (revenue - cost = profit).
// New refuses a Spec that names a path or a type the catalog does not have. Bind refuses a graph that declares anything
// besides {"@path": p} with a catalog path that the Spec binds: a model cannot name a source, a tool, a parameter or
// a field of its own, whatever its output says.
//
// # What the model may choose (ADR-0001 D5, D27)
//
// Within the Spec and nothing else, the model may pick a source and set the parameters declared for it. It does so in
// the graph's "dataRequests" ({id, source, params, bind}), whose schema SchemaFor(spec) generates from the Spec (inside
// DeepSeek's strict subset), so that it can list exactly the Spec's sources, their model-settable parameters and the
// paths each source serves (Spec.Alternatives gives a path more than one source). The nodes still say only {"@path": p}.
// Bind checks every request against the Spec before any fetch: source declared, every parameter declared and not
// session-only, type, range, enum or pattern, required parameters present, no path twice, one request per source, at
// most MaxDataRequests. A request carries no data and nothing comes back to the model.
//
// # Check before Bind
//
// Binder.Check runs everything of Bind that needs no data and calls no Fetcher: the declarations, the data requests,
// the member's values, the parameters of every source that would be fetched and the source of each equation's operands. Bind starts with
// the same code. HOST can so tell a wrong answer of the model (Check fails) from a failure of the data (Bind fails
// after a Check that passed) before it fetches anything.
//
// # Parameters and who wins
//
// Each parameter of a source is checked against its declaration: known name, type, range, enum or pattern, length. A
// parameter that is not declared is an error. Values come from four places, and the precedence is
//
//	pinned by HOST (Request.Params)  >  the member (Request.Set)  >  the model's data request  >  the Spec's default
//
// Pinned values are HOST's own: the release's session values, such as the legal entity. A parameter marked SessionOnly
// cannot be set by anybody else: it is not in the model's schema, a request that names it is refused, and it cannot be
// an input.
//
// The member's values come from controls of the surface (the margin target slider), when HOST fetches the data again
// without a model. The member says "this path has this value" and names no source and no parameter; Spec.Inputs maps the
// path to a parameter. Only a bounded integer, a boolean or an enumeration can be an input, so that such a value cannot
// carry data, and its kind and range must be those the catalog type of the path can show (today: an integer within the
// range of targetBinding), so that a wrong Spec fails in New and not after a fetch. A value for a pinned parameter, for a path that is not an input or for one the graph does not show is
// refused, not ignored. It applies to the source its path is read from, and to no other source of the graph.
// Binder.Inputs lists what the member may set for a graph.
//
// Report.Sources[].Origins says where each value came from; a value of the member is not in the Report.
//
// # What the Binder checks
//
//   - a field the binding names that the source does not return is ErrFieldMissing, never an empty value;
//   - money is integer minor units in the JS safe range plus a currency (the Spec's, checked against the row's currency
//     field when the source has one); floats, strings and booleans are refused. Bare integers go out with the currency
//     and its minor digits in the snapshot (SnapshotCurrency), so New refuses a currency that catalog.MinorDigits does
//     not know, unless MoneyObject is set;
//   - limits on rows per source, rows in the result and bytes of the data model; nothing is truncated silently;
//   - only the fields and columns the Spec names go into the data model: extra fields of a source are dropped.
//
// HOST implements Fetcher over MCP tool calls (idp-mcp). Fetcher is called with the source name and the checked
// parameters only.
package binding
