(function () {
  "use strict";
  var table = document.getElementById("jobs");
  if (!table) {
    return;
  }
  var body = table.tBodies[0];
  var rows = Array.prototype.slice.call(body.rows);
  var filter = document.getElementById("filter");
  var count = document.getElementById("count");
  var facet = document.getElementById("facet");
  var facetText = document.getElementById("facet-text");
  var facets = [["repo", "repository"], ["workflow", "workflow"], ["tier", "tier"], ["node", "node"],
    ["result", "result"]];
  var wanted = [];

  function readFragment() {
    var params = new URLSearchParams(window.location.hash.slice(1));
    var words = [];
    wanted = [];
    for (var i = 0; i < facets.length; i++) {
      var name = facets[i][0];
      if (params.has(name)) {
        var value = params.get(name);
        wanted.push([name, value]);
        words.push(facets[i][1] + " is " + (value === "" ? "not recorded" : JSON.stringify(value)));
      }
    }
    facet.hidden = wanted.length === 0;
    facetText.textContent = "Showing the jobs whose " + words.join(" and ") + ".";
  }

  function apply() {
    var text = filter.value.toLowerCase();
    var shown = 0;
    for (var i = 0; i < rows.length; i++) {
      var row = rows[i];
      var ok = true;
      for (var j = 0; ok && j < wanted.length; j++) {
        ok = row.getAttribute("data-" + wanted[j][0]) === wanted[j][1];
      }
      if (ok && text !== "") {
        ok = row.textContent.toLowerCase().indexOf(text) >= 0;
      }
      row.hidden = !ok;
      if (ok) {
        shown++;
      }
    }
    count.textContent = "Showing " + shown + " of " + rows.length + (rows.length === 1 ? " job." : " jobs.");
  }

  // A cell with nothing behind it (class "missing", and for a figure an empty
  // sort key) goes last whichever way the column is sorted.
  function missing(cell) {
    return cell.classList.contains("missing") || cell.getAttribute("data-sort") === "";
  }
  function compare(col, numeric, ascending) {
    return function (a, b) {
      var x = a.cells[col];
      var y = b.cells[col];
      var xm = missing(x);
      var ym = missing(y);
      if (xm || ym) {
        return (xm ? 1 : 0) - (ym ? 1 : 0);
      }
      if (numeric) {
        var d = Number(x.getAttribute("data-sort")) - Number(y.getAttribute("data-sort"));
        return ascending ? d : -d;
      }
      var c = x.textContent.localeCompare(y.textContent);
      return ascending ? c : -c;
    };
  }

  var headers = table.tHead.rows[0].cells;
  function sortBy(event) {
    var button = event.currentTarget;
    var th = button.parentNode;
    var numeric = button.getAttribute("data-type") === "num";
    var current = th.getAttribute("aria-sort");
    var ascending = current ? current !== "ascending" : !numeric;
    for (var i = 0; i < headers.length; i++) {
      headers[i].removeAttribute("aria-sort");
    }
    th.setAttribute("aria-sort", ascending ? "ascending" : "descending");
    var sorted = rows.slice().sort(compare(Number(button.getAttribute("data-col")), numeric, ascending));
    for (var j = 0; j < sorted.length; j++) {
      body.appendChild(sorted[j]);
    }
  }

  var buttons = table.querySelectorAll("thead button[data-col]");
  for (var i = 0; i < buttons.length; i++) {
    buttons[i].addEventListener("click", sortBy);
  }
  filter.addEventListener("input", apply);
  window.addEventListener("hashchange", function () {
    readFragment();
    apply();
  });
  document.getElementById("controls").hidden = false;
  readFragment();
  apply();
})();
