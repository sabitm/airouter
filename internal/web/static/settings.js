document.querySelectorAll("[data-export-picker]").forEach(function (picker) {
  const select = picker.querySelector("select");
  const add = picker.querySelector("[data-export-add]");
  const list = picker.querySelector("[data-export-selection]");
  const name = select.name;
  const initial = Array.from(select.selectedOptions);

  function updateButton() {
    const option = select.selectedOptions[0];
    add.disabled = !option || !option.value || option.disabled;
  }

  function addOption(option) {
    if (!option || !option.value || option.disabled) return;
    const label = option.text;
    const item = document.createElement("li");
    item.className = "export-selection-item";
    const text = document.createElement("div");
    text.textContent = label;
    if (option.title) {
      const hint = document.createElement("p");
      hint.className = "export-deps";
      hint.textContent = option.title;
      text.appendChild(hint);
    }

    const input = document.createElement("input");
    input.type = "hidden";
    input.name = name;
    input.value = option.value;
    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "link danger";
    remove.textContent = "Remove";
    remove.setAttribute("aria-label", "Remove " + label);
    remove.addEventListener("click", function () {
      option.disabled = false;
      item.remove();
      updateButton();
      select.focus();
    });

    item.append(text, input, remove);
    list.appendChild(item);
    option.disabled = true;
  }

  // The original multi-select submits without JS. Once enhanced, only added
  // items submit; a choice still in the dropdown does not count.
  select.removeAttribute("name");
  select.multiple = false;
  select.removeAttribute("size");
  select.prepend(new Option(select.dataset.placeholder, ""));
  initial.forEach(addOption);
  select.value = "";
  add.hidden = false;
  updateButton();

  select.addEventListener("change", updateButton);
  add.addEventListener("click", function () {
    addOption(select.selectedOptions[0]);
    select.value = "";
    updateButton();
    select.focus();
  });
});
