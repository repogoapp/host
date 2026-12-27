# Charts in HTML

Chart.js 4 is built in too, with its date axis: the one library a page may
load. Ask for it as usual, and the app puts its own copy in, offline:

<script src="https://cdn.jsdelivr.net/npm/chart.js@4"></script>

Then new Chart(canvas, {...}) in the page's script. No plugins. Put each
canvas in a box with a set height and maintainAspectRatio: false. A few bars
or a sparkline are lighter as plain elements or SVG.
