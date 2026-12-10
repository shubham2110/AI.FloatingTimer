# FloatingTimer browser telemetry

OverlayTimer.exe includes the default Faro collector. A grafana-telemetry.json file beside the executable is optional and overrides that collector when valid. The browser sends batches directly to Grafana Faro. Configure the exact dashboard origins in Frontend Observability. This stack allows http://localhost:18082, http://localhost:18130 and https://pg.xlr.ovh.

The exporter records page transitions, control clicks, interactions with visible fields, checkbox states, form submissions and browser errors. Each browser page load has an anonymous session ID and ordered action steps. Text, selected values, filenames and form contents stay local. A random session identifier lasts for the current page. Billing and chat contents stay local.

Use the private FloatingTimer UI Usage and FloatingTimer UI Journeys dashboards to analyze these events. Import their matching JSON files from this directory to restore them. The model uses this stack's Faro app ID and Loki source.

Reuse the workspace folder work/floatingtimer-test and ports 18129 and 18130 for local smoke tests.
