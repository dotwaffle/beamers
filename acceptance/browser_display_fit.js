(frame, width, height) => {
  const page = frame.contentDocument;
  const view = frame.contentWindow;
  if (view.innerWidth !== width || view.innerHeight !== height) {
    return `the frame viewport is ${view.innerWidth}x${view.innerHeight}, want ${width}x${height}`;
  }
  // The fixture leaves each Stage Timer for the client to paint. Paint the
  // largest state that a block can show: overtime past one hour, at the
  // urgent threshold, with a Forecast End line.
  for (const timer of page.querySelectorAll('section[data-widget="stage-timer"]')) {
    timer.setAttribute("data-timer-emphasis", "urgent");
    timer.setAttribute("data-timer-overtime", "true");
    timer.querySelector("[data-stage-timer-clock]").textContent = "+1:23:45";
    timer.querySelector("[data-timer-direction]").textContent = "Overtime";
    timer.querySelector("[data-timer-emphasis-label]").textContent = "Urgent";
    if (![...timer.children].some((child) => child.textContent.startsWith("Forecast End"))) {
      const forecastEnd = page.createElement("p");
      forecastEnd.textContent = "Forecast End: 2026-08-21 12:15";
      const progress = timer.querySelector(".display-progress");
      if (progress) {
        progress.before(forecastEnd);
      } else {
        timer.append(forecastEnd);
      }
    }
  }
  // A title and a Lane name can hold 200 characters.
  const longest = "Wide Words ".repeat(19) + "Last";
  for (const text of page.querySelectorAll(
    '.display-stage-timer > h2, .display-stage-timer-lane, article[data-slot] > h3, .display-session-lane',
  )) {
    text.textContent = longest;
  }
  const viewport = {top: 0, left: 0, bottom: view.innerHeight, right: view.innerWidth};
  const inside = (inner, outer) => inner.top >= outer.top - 0.5 &&
    inner.bottom <= outer.bottom + 0.5 &&
    inner.left >= outer.left - 0.5 &&
    inner.right <= outer.right + 0.5;
  const problems = [];
  const check = (name, selector, count) => {
    const found = [...page.querySelectorAll(selector)];
    if (found.length !== count) {
      problems.push(`found ${found.length} ${name}, want ${count}`);
    }
    found.forEach((element, index) => {
      const bounds = element.getBoundingClientRect();
      const region = element.closest(".display-region").getBoundingClientRect();
      if (bounds.width === 0 || bounds.height === 0 ||
        !inside(bounds, viewport) || !inside(bounds, region)) {
        problems.push(
          `${name} ${index + 1} at ${Math.round(bounds.top)}-${Math.round(bounds.bottom)} ` +
          `is outside the ${view.innerWidth}x${view.innerHeight} viewport or its Region`,
        );
      }
    });
  };
  // Each block and card must also hold its own content, so that one does
  // not cover the next. A line of text that the layout sizes to no height
  // is also lost.
  const contain = (name, selector) => {
    page.querySelectorAll(selector).forEach((holder, index) => {
      const outer = holder.getBoundingClientRect();
      for (const child of holder.children) {
        const bounds = child.getBoundingClientRect();
        if (view.getComputedStyle(child).display !== "none" && child.textContent.trim() !== "" &&
          (bounds.width === 0 || bounds.height === 0)) {
          problems.push(
            `${name} ${index + 1} sizes its ${child.localName} "${child.textContent.slice(0, 20)}" to nothing`,
          );
          continue;
        }
        if (bounds.width > 0 && bounds.height > 0 && !inside(bounds, outer)) {
          problems.push(
            `${name} ${index + 1} at ${Math.round(outer.top)}-${Math.round(outer.bottom)} ` +
            `does not hold its ${child.localName} "${child.textContent.slice(0, 20)}" ` +
            `at ${Math.round(bounds.top)}-${Math.round(bounds.bottom)}`,
          );
        }
      }
    });
  };
  contain("Stage Timer", 'section[data-widget="stage-timer"]');
  contain("Now / Next card", '[data-widget="now-next"] article[data-slot]');
  check("clock", "[data-stage-timer-clock]", 2);
  check("Now card", 'article[data-slot="now"]', 2);
  check("Next card", 'article[data-slot="next"]', 1);
  return problems.join("; ");
}
