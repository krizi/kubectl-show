const {parsers} = require('prettier/plugins/yaml');
const {parseAllDocuments, visit} = require('yaml');

function expandCollections(source) {
  // Keep scalar spellings (including Kubernetes YAML 1.1 values such as 0644).
  const documents = parseAllDocuments(source, {
    schema: 'failsafe',
    resolveKnownTags: false,
    uniqueKeys: false,
  });
  let changed = false;
  for (const document of documents) {
    if (document.errors.length) throw document.errors[0];
    visit(document, {
      Collection(_, collection) {
        if (collection.flow && collection.items.length) {
          collection.flow = false;
          changed = true;
        }
      },
    });
  }
  return changed ? documents.map((document) => document.toString({lineWidth: 0})).join('') : source;
}

module.exports = {
  parsers: {
    yaml: {
      ...parsers.yaml,
      preprocess: expandCollections,
    },
  },
};
