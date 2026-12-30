(function () {
  try {
    var saved = localStorage.getItem("pc-control-mcp-pro-theme");
    if (saved === "light" || saved === "dark") {
      document.documentElement.setAttribute("data-theme", saved);
    }
  } catch (e) {}
})();
