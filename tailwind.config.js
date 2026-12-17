/** @type {import('tailwindcss').Config} */
module.exports = {
  content: ['./public/admin.html', './public/admin.js'],
  theme: {
    extend: {
      fontFamily: { sans: ['Inter', 'system-ui', 'sans-serif'] },
    },
  },
  plugins: [],
};
