# Sphinx configuration for the published bench report: the documentation
# page docs/topics/network-bench.rst on its own, with ANet's theme and its
# translations. Build from the repository root:
#
#   sphinx-build -c tools/netbench/site docs <out>/en
#   SPHINX_LANGUAGE=zh_CN sphinx-build -c tools/netbench/site docs <out>/zh_CN
#
# tools/netbench/site/publish.sh builds both and publishes them.
import os

_docs = os.path.normpath(os.path.join(os.path.dirname(__file__), "..", "..", "..", "docs"))

project = "ANet-Network-Bench"
author = "Agent Network"
copyright = "Agent Network"
language = os.environ.get("SPHINX_LANGUAGE") or "en"
locale_dirs = [os.path.join(_docs, "locale")]
gettext_compact = False
extensions = ["sphinx_copybutton"]

root_doc = "topics/network-bench"
include_patterns = ["topics/network-bench.rst"]
source_suffix = {".rst": "restructuredtext"}
templates_path = [os.path.join(os.path.dirname(__file__), "_templates")]

html_theme = "sphinx_rtd_theme"
html_logo = os.path.join(_docs, "_static", "anet-logo.svg")
html_favicon = os.path.join(_docs, "_static", "favicon.ico")
html_static_path = [os.path.join(_docs, "_static")]
html_css_files = ["custom.css"]
html_title = "ANet-Network-Bench"
html_show_sourcelink = False
html_copy_source = False
html_theme_options = {
    "logo_only": True,
    "navigation_depth": 3,
    "collapse_navigation": False,
    "style_nav_header_background": "#1A1C1F",
}
copybutton_prompt_text = r"\$ |>>> |\.\.\. "
copybutton_prompt_is_regexp = True
